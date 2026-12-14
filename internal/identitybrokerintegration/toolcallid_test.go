package identitybrokerintegration_test

import (
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/identitybroker"
)

// TestTheBrokerRecordsTheToolCallIDsATranscriptReadFollows pins the broker
// core's tool call ID check to session.ValidToolCallID. The core imports no
// Mecatl package, so it keeps its own copy: an ID the broker records and a
// transcript read refuses, or the reverse, would be a reference no one can
// follow.
func TestTheBrokerRecordsTheToolCallIDsATranscriptReadFollows(t *testing.T) {
	if identitybroker.MaxToolCallIDBytes != session.MaxToolCallIDBytes {
		t.Fatalf("the broker bounds tool call IDs at %d bytes, a transcript read at %d", identitybroker.MaxToolCallIDBytes, session.MaxToolCallIDBytes)
	}
	ids := []string{
		"toolu_01A", "call_abc-123:x/y", "呼び出し", "a",
		strings.Repeat("a", session.MaxToolCallIDBytes), strings.Repeat("a", session.MaxToolCallIDBytes+1),
		strings.Repeat("é", session.MaxToolCallIDBytes/2), strings.Repeat("é", session.MaxToolCallIDBytes/2) + "a",
		"", " ", "toolu 1", "toolu\t1", "toolu\n", "toolu\x01", "toolu\x7f", "toolu\u00a0", "toolu\u200b", "toolu\u202e", "toolu\u2028", "\xff", "toolu\xc3",
	}
	accepted := 0
	for _, id := range ids {
		broker, read := identitybroker.ValidToolCallID(id), session.ValidToolCallID(session.ToolCallID(id))
		if broker != read {
			t.Errorf("tool call ID %q: the broker accepts it: %v, a transcript read: %v", id, broker, read)
		}
		if read {
			accepted++
		}
	}
	// Positive and negative controls: the set exercises both answers.
	if accepted == 0 || accepted == len(ids) {
		t.Fatalf("%d of %d IDs accepted, want some of each", accepted, len(ids))
	}
}
