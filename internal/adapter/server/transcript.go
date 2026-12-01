package server

import (
	"context"
	"errors"
	"fmt"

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
)

// TranscriptPoint is where the referenced tool call was found.
type TranscriptPoint struct {
	ToolCallID       session.ToolCallID
	Status           string
	MessageIndex     int
	ArchivedMessages []session.Message
}

// GetTranscript performs exactly one ownership-checked SessionStore load and
// returns its current Conversation. It deliberately bypasses run entry: no
// environment resolution, engine rehydration, lease, or persistence occurs.
// A non-empty ref also locates the point an audit record references (audit.md,
// "Following a call in an investigation"); the ownership check is the same.
//
// Shortcut: only the session's owner opens a transcript from an audit
// reference; investigators cannot open other users' transcripts; removed by #3071.
func (s *Service) GetTranscript(ctx context.Context, id session.SessionID, ref TranscriptReference) (*SessionTranscript, error) {
	if s.cfg.OwnershipEnforced {
		// Option 2: a transcript-load failure is absence-shaped for every caller.
		// A failed decode leaves no trustworthy owner to compare, and returning an
		// actionable storage error would disclose that a caller-selected id exists.
		// This deliberately trades owner-visible diagnostics for non-disclosure.
		sess, err := s.GetSession(ctx, id)
		if err != nil {
			return nil, err
		}
		return s.transcriptAt(ctx, sess, ref)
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
	return s.transcriptAt(ctx, sess, ref)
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
		return &SessionTranscript{
			SessionID: sess.ID, Activity: t.Activity,
			Point: &TranscriptPoint{ToolCallID: ref.ToolCallID, Status: PointOtherIncarnation},
		}, nil
	}
	if ref.ToolCallID == "" {
		return t, nil
	}
	t.Point = &TranscriptPoint{ToolCallID: ref.ToolCallID, Status: PointNotKept}
	if i := callIndex(t.Messages, ref.ToolCallID); i >= 0 {
		t.Point.Status, t.Point.MessageIndex = PointInTranscript, i
		return t, nil
	}
	archived, i, err := s.archivedCall(ctx, sess.ID, ref.ToolCallID)
	if err != nil {
		// A failed read is not evidence the call is not kept: the caller
		// retries rather than taking not_kept as the answer.
		return nil, fmt.Errorf("%w: compaction archive storage unavailable", ErrInternal)
	}
	if i >= 0 {
		t.Point.Status, t.Point.MessageIndex, t.Point.ArchivedMessages = PointInCompactionArchive, i, archived
	}
	return t, nil
}

// archivedCall returns the projected messages of the first compaction archive
// in id's event log that holds call, and the index of the message that made
// it; -1 when none does. Each archive holds the whole history its compaction
// replaced, so any archive that holds the call holds the message that made
// it; the first one is returned. The event log is optional, so a deployment
// without one, or with one that outlives its sessions, answers -1: the point
// is not kept. A log that fails to read returns the error.
//
// Shortcut: a helper's compaction archive is not kept in its event log, so a
// helper's call that compaction removed answers not kept; removed by #3075.
func (s *Service) archivedCall(ctx context.Context, id session.SessionID, call session.ToolCallID) ([]session.Message, int, error) {
	if s.cfg.EventLog == nil || !s.cfg.EventLogDeletedWithSession {
		return nil, -1, nil
	}
	for ev, err := range s.cfg.EventLog.Read(ctx, id) {
		if err != nil {
			s.cfg.Diagnostics.Log(ctx, port.LevelWarn, "compaction archive read failed", "session", id, "error", err)
			return nil, -1, err
		}
		if ev.Type != session.EvCompactionArchive || ev.CompactionArchive == nil {
			continue
		}
		messages := transcriptMessages(ev.CompactionArchive.Replaced)
		if i := callIndex(messages, call); i >= 0 {
			return messages, i, nil
		}
	}
	return nil, -1, nil
}

// callIndex returns the index of the message in messages that made call, or
// -1.
func callIndex(messages []session.Message, call session.ToolCallID) int {
	for i, m := range messages {
		for _, c := range m.ToolCalls {
			if c.ID == call {
				return i
			}
		}
	}
	return -1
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
