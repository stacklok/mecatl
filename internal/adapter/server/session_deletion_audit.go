package server

import (
	"context"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/apiaudit"
)

// recordSessionDeleted records that sess, a host session whose durable record
// is gone, was deleted for cause, and for a retention delete the limit that
// selected it. A transcript an audit record references can then be found
// deleted, with why, rather than missing (audit.md, "Transcript retention").
// The record is queued: the delete never waits on it.
func (s *Service) recordSessionDeleted(ctx context.Context, sess *session.Session, cause, retentionReason string) {
	s.cfg.Audit.SessionDeleted(ctx, apiaudit.SessionDeletion{
		HostSessionID: string(sess.ID), Incarnation: string(sess.Incarnation()), Kind: string(sess.Kind),
		Owner: sess.Owner, Cause: cause, RetentionReason: retentionReason,
	})
}
