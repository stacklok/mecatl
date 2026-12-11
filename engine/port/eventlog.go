package port

import (
	"context"
	"iter"

	"github.com/stacklok/mecatl/engine/session"
)

// EventLog is the append-only, per-session DURABLE record of a run's event
// stream — the rich timeline (live reasoning, ask/verdict pairs, delegation
// lifecycle) that the gRPC/HTTP relay otherwise emits and discards. It is a
// SEPARATE port from port.EventSink: a Sink is a synchronous live MIRROR of the
// loop's emits (telemetry, ACP), whereas an EventLog is durable storage that a
// later consumer reads back chronologically. The two never share a code path —
// the loop is storage-agnostic (it only emits), and the persistence happens at
// the server relay, beside the existing awaiting-ask Persist.
//
// The log stores ALREADY-REDACTED events: the event stream is itself the
// redaction boundary (Subagent/Parallel payloads are metadata-only, Team
// previews are capped, surfaced child asks are clamped — gauntlet #7), so the
// log inherits that discipline and adds no new redaction code. The relay may
// coalesce same-turn message/reasoning deltas into one event of each kind before
// calling Append; their text and first-observed kind ordering remain exact, while
// the live client still receives every original delta unchanged.
//
// Both the local JSONL adapter (3a) and the gRPC driver (3c) implement this one
// contract; a remote driver maps Read 1:1 onto a server-streaming RPC.
//
// CONCURRENCY: implementations MUST be safe for concurrent Append and Read across
// session ids — the server shares ONE EventLog across all relay goroutines (every
// in-flight run appends through it at once). Per-id append order need only be
// well-defined for a SINGLE session's appends, which the server serialises (one
// relay loop per run).
type EventLog interface {
	// Append durably records ev under the session id.
	//
	// DURABILITY OBLIGATION: Append must be durable before it returns nil — the
	// record is on stable storage (or committed to the backing service) by the
	// time nil is returned. An implementation that CANNOT guarantee that returns
	// an error rather than buffering silently. A non-nil error may have happened
	// before OR after the record committed (for example, a post-write sync can
	// fail), so the commit outcome is indeterminate to the caller. The caller
	// therefore MUST NOT retry: retrying could duplicate a committed event. (The
	// relay logs a WARN on failure and never aborts the run — a broken log must not
	// break the live stream — but it relies on nil meaning durable, so a silent
	// in-memory buffer that may lose the record on crash is a contract violation,
	// not a valid optimisation.)
	//
	// AT-MOST-ONCE / NO DEDUP: the caller appends each event AT MOST ONCE and
	// never retries, so implementations need NOT deduplicate. The log is keyed by
	// APPEND ORDER: session.Event.Seq is monotonic within a run, but the contract
	// is raw append order — implementations MUST NOT reorder by Seq (or anything
	// else); Read returns events in the exact order Append received them.
	Append(ctx context.Context, id session.SessionID, ev session.Event) error

	// Read returns the session's recorded events in APPEND order as a lazy
	// iterator, matching the LLMProvider.Stream idiom: it is streamable (maps
	// 1:1 to a server-streaming Read RPC and avoids a unary size cap on a long
	// log) and yields each event with a per-item error.
	//
	// IMPLEMENTER OBLIGATION: on an infrastructure fault (an undecodable record,
	// an unknown format tag, an I/O fault) Read yields (session.Event{}, err) and
	// then RETURNS — it yields no further events after an error. A MISS — no log
	// recorded for the id — yields an EMPTY sequence, not an error: absence is
	// data, exactly like an empty conversation. An implementation MUST release any
	// resource it opened (file handle, stream) when the consumer breaks out of the
	// range early, exactly like a well-behaved iter.Seq2.
	Read(ctx context.Context, id session.SessionID) iter.Seq2[session.Event, error]
}

// EventLogDeleter is the OPTIONAL delete seam an EventLog may additionally
// implement. It is a separate interface (EventLog stays Append and Read) and a
// consumer discovers it by type assertion, exactly like PrunableStore.
//
// It exists for a log that is a SEPARATE value from the session store. A store
// that is also the log (the JSONL and Redis stores) already removes the
// session's events from its own Delete, as one of the sidecar records it keeps
// for the id, and need not implement this interface. A log that is its own
// value has no other way to be told that the session is gone.
//
// The server calls DeleteEvents after the store has deleted the session: after
// PrunableStore.Delete succeeded, or after ConditionalPrunableStore's
// DeleteSessionIfUnchanged returned true. A candidate that changed and was kept
// never reaches it. A log that does not implement the interface keeps its
// records for the id, and a host that wants them gone has to remove them itself.
// The server logs a failed delete and does not retry it, so removing the events
// of a separate log is best effort: a delete that succeeds for the caller does
// not prove the events are gone.
//
// The store delete comes first, so the id is free again before DeleteEvents runs.
// A create of the same explicit id (server.WithSessionID) that saves its session
// and appends its first event inside that window loses the event to DeleteEvents.
// The window is normally short, and the server bounds the call at 10 seconds. The
// create path takes no session lease, so the lease does not close it. A host that
// reuses ids should not re-create an id right after deleting it, or should keep
// the log in the store so that Delete removes both in one operation.
type EventLogDeleter interface {
	// DeleteEvents removes every record the log holds for id. It is IDEMPOTENT:
	// an id with no records, and an id never appended to, is success. After it
	// returns nil, Read for the id yields an empty sequence and a later Append
	// starts a new log; a cursor log also expires every outstanding cursor for
	// the id. A non-nil error is an infrastructure failure, never "not found".
	DeleteEvents(ctx context.Context, id session.SessionID) error
}
