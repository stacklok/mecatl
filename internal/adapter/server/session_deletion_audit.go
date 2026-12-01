package server

import (
	"context"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/apiaudit"
)

// sessionRecordGone runs once a delete path has removed sess's durable
// record, before anything that can still fail and return: it closes the
// session's identity broker session and records the deletion with its cause
// and, for a retention delete, the limit that selected it (a
// sessionretention reason, "age" or "cap"). The owner delete and every
// retention delete call it, so a transcript an audit record references is
// found deleted, with why, rather than missing (audit.md, "Transcript
// retention"). Three cases close the broker session alone:
//   - a delete that finds the record already gone, since the path that
//     removed it recorded the deletion and its cause;
//   - the end of a scheduled run, which is not a deletion;
//   - and, outside this helper, the rollback of team members whose setup
//     failed before they ran: no audit record references them.
func (s *Service) sessionRecordGone(ctx context.Context, sess *session.Session, cause, retentionReason string) {
	s.closeIdentityBrokerSession(ctx, sess)
	s.cfg.Audit.SessionDeleted(ctx, apiaudit.SessionDeletion{
		HostSessionID: string(sess.ID), Incarnation: string(sess.Incarnation()), Kind: string(sess.Kind),
		Owner: sess.Owner, Cause: cause, RetentionReason: retentionReason,
	})
}
