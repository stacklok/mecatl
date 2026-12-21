package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// ActivityReplayStatus describes the optional EventLog activity plane. EventLog
// has no completeness attestation, so Complete and Authoritative remain false.
type ActivityReplayStatus struct {
	Available     bool
	Complete      bool
	Authoritative bool
}

// SessionTranscript is the coherent, human-displayable projection of one loaded
// session aggregate. Harness control continuations are omitted; a successful load
// is complete even when Messages is empty.
type SessionTranscript struct {
	SessionID    session.SessionID
	Messages     []session.Message
	Complete     bool
	Activity     ActivityReplayStatus
	Kind         session.SessionKind
	Relationship session.SessionRelationship
	// Point locates the tool call the read named, or reports that its
	// incarnation is not the session's; nil when the read named neither, or
	// named only an incarnation that matches.
	Point *TranscriptPoint
}

// TranscriptReference names the point an audit record references: the
// session's incarnation and the tool call its agent made. Either may be empty.
type TranscriptReference struct {
	Incarnation session.IncarnationID
	ToolCallID  session.ToolCallID
}

// The statuses of a TranscriptPoint.
const (
	// PointInTranscript: Messages[MessageIndex] made the call.
	PointInTranscript = "transcript"
	// PointInCompactionArchive: compaction removed the call from the
	// transcript, and ArchivedMessages[MessageIndex] made it.
	PointInCompactionArchive = "compaction_archive"
	// PointNotKept: neither the transcript nor a compaction archive the
	// server can follow holds the call.
	PointNotKept = "not_kept"
	// PointOtherIncarnation: the session has another incarnation, so the
	// transcript shows no conversation.
	PointOtherIncarnation = "other_incarnation"
	// PointAmbiguous: more than one message the server can see made a call
	// with this ID, so the reference names none of them; MessageIndex is
	// unset.
	PointAmbiguous = "ambiguous"
)

// TranscriptPoint is where the referenced tool call was found.
type TranscriptPoint struct {
	ToolCallID       session.ToolCallID
	Status           string
	MessageIndex     int
	ArchivedMessages []session.Message
}

// GetTranscript performs one ownership-checked SessionStore load and returns
// its current Conversation. It deliberately bypasses run entry: no
// environment resolution, engine rehydration, lease, or persistence occurs.
// A non-empty ref also locates the point an audit record references (audit.md,
// "Following a call in an investigation"); a reference that reads compaction
// archives loads the session a second time, with the same ownership check.
//
// Shortcut: only the session's owner opens a transcript from an audit
// reference; investigators cannot open other users' transcripts; removed by #3071.
func (s *Service) GetTranscript(ctx context.Context, id session.SessionID, ref TranscriptReference) (*SessionTranscript, error) {
	sess, err := s.loadTranscriptSession(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.transcriptAt(ctx, sess, ref)
}

// loadTranscriptSession is the ownership-checked load of id a transcript read
// makes, the first time and after reading compaction archives.
func (s *Service) loadTranscriptSession(ctx context.Context, id session.SessionID) (*session.Session, error) {
	if s.cfg.OwnershipEnforced {
		// Option 2: a transcript-load failure is absence-shaped for every caller.
		// A failed decode leaves no trustworthy owner to compare, and returning an
		// actionable storage error would disclose that a caller-selected id exists.
		// This deliberately trades owner-visible diagnostics for non-disclosure.
		return s.GetSession(ctx, id)
	}

	sess, err := s.cfg.Store.Load(ctx, id)
	if err != nil {
		if errors.Is(err, port.ErrSessionNotFound) {
			return nil, fmt.Errorf("%w: %q", ErrNotFound, id)
		}
		s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "session transcript load failed", "session", id, "error", err)
		return nil, fmt.Errorf("%w: transcript storage unavailable", ErrInternal)
	}
	if sess == nil {
		return nil, fmt.Errorf("%w: load transcript returned nil session", ErrInternal)
	}
	return sess, nil
}

// transcriptAt returns sess's transcript and, for a non-empty ref, the point
// it references. A session of another incarnation is not the conversation
// the reference names, so its transcript is withheld: the reference leads to
// no other conversation.
func (s *Service) transcriptAt(ctx context.Context, sess *session.Session, ref TranscriptReference) (*SessionTranscript, error) {
	t, err := s.transcriptFromSession(sess)
	if err != nil || ref == (TranscriptReference{}) {
		return t, err
	}
	if ref.Incarnation != "" && ref.Incarnation != sess.Incarnation() {
		return otherIncarnation(t, ref), nil
	}
	if ref.ToolCallID == "" {
		return t, nil
	}
	calls := map[callContent]bool{}
	inTranscript := callsIn(t.Messages, ref.ToolCallID, calls)
	archives, err := s.scanArchives(ctx, sess.ID, ref.ToolCallID, calls)
	if err != nil {
		// A failed read is not evidence the call is not kept: the caller
		// retries rather than taking not_kept as the answer.
		return nil, fmt.Errorf("%w: compaction archive storage unavailable", ErrInternal)
	}
	if archives.read {
		// The archives were read by session ID alone. A session deleted
		// and created again meanwhile has a new incarnation, and its log
		// may be what the read saw. The reload checks ownership as the first
		// load did, so another owner's new session is not found.
		again, err := s.loadTranscriptSession(ctx, sess.ID)
		if err != nil {
			return nil, err
		}
		if again.Incarnation() != sess.Incarnation() {
			return otherIncarnation(t, ref), nil
		}
	}
	t.Point = &TranscriptPoint{ToolCallID: ref.ToolCallID, Status: PointNotKept}
	switch {
	case len(inTranscript) > 1 || archives.repeated || len(calls) > 1:
		t.Point.Status = PointAmbiguous
	case len(inTranscript) == 1:
		t.Point.Status, t.Point.MessageIndex = PointInTranscript, inTranscript[0]
	case archives.index >= 0:
		t.Point.Status, t.Point.MessageIndex, t.Point.ArchivedMessages = PointInCompactionArchive, archives.index, archives.messages
	}
	return t, nil
}

// otherIncarnation is the answer to a reference to another incarnation of
// the session t shows: the point, and no conversation.
func otherIncarnation(t *SessionTranscript, ref TranscriptReference) *SessionTranscript {
	return &SessionTranscript{
		SessionID: t.SessionID, Activity: t.Activity,
		Point: &TranscriptPoint{ToolCallID: ref.ToolCallID, Status: PointOtherIncarnation},
	}
}

// EventLogDeletedWithSession reports that log is store itself, as with the
// JSONL and Redis stores, whose Delete removes a session's events with its
// record; only then does a compaction archive in log belong to the session's
// current incarnation. The in-memory store's sibling log, a log behind an
// event-log driver, and no log at all may outlive a deleted session, so an
// archive in them may be from an earlier session saved under the same ID. A
// separate log that implements port.EventLogDeleter is emptied by the
// server's delete, but its failure is only logged and a session removed
// before the interface existed left its records, so it is not counted here.
// It is derived from the store and log the server holds, so composition
// cannot set it apart from them.
func EventLogDeletedWithSession(store port.SessionStore, log port.EventLog) bool {
	s, ok := log.(port.SessionStore)
	// Only pointers are compared: two values of one uncomparable type would
	// panic.
	return ok && store != nil && reflect.TypeOf(s).Kind() == reflect.Pointer && s == store
}

// archiveScan is what the compaction archives in a session's event log say
// about one tool call.
type archiveScan struct {
	// read reports that the event log was read.
	read bool
	// messages is the first archive that holds the call, and index the
	// message in it that made the call; -1 when no archive holds it.
	messages []session.Message
	index    int
	// repeated reports that one archive holds two messages that made the
	// call.
	repeated bool
}

// scanArchives reads the compaction archives in id's event log for call,
// adding the content of each call it finds to calls. Each archive holds the
// whole history its compaction replaced, so the same call can appear in
// several archives and in the transcript; its content tells those copies
// from another call that reused its ID. The event log is optional, so a
// deployment without one, or with one that outlives its sessions, reads
// nothing. A log that fails to read returns the error.
//
// Shortcut: a helper's compaction archive is not kept in its event log, so a
// helper's call that compaction removed answers not kept; removed by #3075.
func (s *Service) scanArchives(ctx context.Context, id session.SessionID, call session.ToolCallID, calls map[callContent]bool) (archiveScan, error) {
	scan := archiveScan{index: -1}
	if !EventLogDeletedWithSession(s.cfg.Store, s.cfg.EventLog) {
		return scan, nil
	}
	scan.read = true
	for ev, err := range s.cfg.EventLog.Read(ctx, id) {
		if err != nil {
			s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "compaction archive read failed", "session", id, "error", err)
			return scan, err
		}
		if ev.Type != session.EvCompactionArchive || ev.CompactionArchive == nil {
			continue
		}
		messages := transcriptMessages(ev.CompactionArchive.Replaced)
		found := callsIn(messages, call, calls)
		scan.repeated = scan.repeated || len(found) > 1
		if len(found) > 0 && scan.index < 0 {
			scan.messages, scan.index = messages, found[0]
		}
	}
	return scan, nil
}

// callContent is what a tool call asked for: two calls with one ID and
// different content are different calls.
type callContent struct{ name, args, item string }

// callsIn returns the indexes of the messages in messages that made call,
// adding the content of each to calls.
func callsIn(messages []session.Message, call session.ToolCallID, calls map[callContent]bool) []int {
	var found []int
	for i, m := range messages {
		for _, c := range m.ToolCalls {
			if c.ID != call {
				continue
			}
			found = append(found, i)
			var args bytes.Buffer
			if json.Compact(&args, c.Args) != nil {
				args.Reset()
				args.Write(c.Args)
			}
			calls[callContent{name: c.Name, args: args.String(), item: c.ItemID}] = true
		}
	}
	return found
}

func (s *Service) transcriptFromSession(sess *session.Session) (*SessionTranscript, error) {
	if !validSessionIdentityMetadata(sess.ID, sess.Relationship) {
		return nil, fmt.Errorf("%w: transcript contains invalid session identity metadata", ErrInternal)
	}
	return &SessionTranscript{
		SessionID:    sess.ID,
		Messages:     transcriptMessages(sess.Conversation.Messages),
		Complete:     true,
		Kind:         sess.Kind,
		Relationship: sess.Relationship,
		Activity: ActivityReplayStatus{
			Available: s.cfg.EventLog != nil,
		},
	}, nil
}

// transcriptMessages projects model history for human display without mutating
// it. Only positively proven, text-only harness continuations that are neither
// summaries nor genuine prompts are internal control messages.
func transcriptMessages(messages []session.Message) []session.Message {
	projected := make([]session.Message, 0, len(messages))
	for _, message := range messages {
		if message.Role == session.RoleUser &&
			message.UserPromptProvenance == session.UserPromptProvenanceHarness &&
			len(message.Parts) == 0 &&
			!session.IsSynthesisedSummary(message.Text) &&
			!session.IsGenuineUserPrompt(message) {
			continue
		}
		projected = append(projected, message)
	}
	return projected
}
