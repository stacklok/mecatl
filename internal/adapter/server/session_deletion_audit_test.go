package server_test

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/apiaudit"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// TestEveryDeletionPathRecordsItsCause pins that each path that deletes a
// host session records the deletion with the session, its incarnation, and
// why, including a delete that finds the record already gone. A reference to
// the session's transcript then leads to that record, not to nothing.
func TestEveryDeletionPathRecordsItsCause(t *testing.T) {
	type deletion func(*server.Service, *memstore.Store, context.Context, session.SessionID) error
	candidate := func(reason string) deletion {
		return func(svc *server.Service, store *memstore.Store, ctx context.Context, _ session.SessionID) error {
			page, err := store.PageSessionMetadata(ctx, port.SessionMetadataPageRequest{Limit: 10})
			if err != nil || len(page.Sessions) != 1 {
				t.Fatalf("metadata page = %+v, %v", page, err)
			}
			return svc.DeleteSessionForRetentionCandidate(ctx, page.Sessions[0], reason)
		}
	}
	for name, tc := range map[string]struct {
		del           deletion
		lost          bool
		cause, reason string
	}{
		"owner delete": {
			del: func(svc *server.Service, _ *memstore.Store, ctx context.Context, id session.SessionID) error {
				return svc.DeleteSession(ctx, id)
			},
			cause: apiaudit.DeletionOwner,
		},
		"owner delete already gone": {
			del: func(svc *server.Service, _ *memstore.Store, ctx context.Context, id session.SessionID) error {
				return svc.DeleteSession(ctx, id)
			},
			lost: true, cause: apiaudit.DeletionOwner,
		},
		"retention by age":   {del: candidate("age"), cause: apiaudit.DeletionRetention, reason: "age"},
		"retention by count": {del: candidate("cap"), cause: apiaudit.DeletionRetention, reason: "cap"},
		"retention callback": {
			del: func(svc *server.Service, _ *memstore.Store, ctx context.Context, id session.SessionID) error {
				return svc.DeleteSessionForRetention(ctx, id)
			},
			cause: apiaudit.DeletionRetention,
		},
		"retention callback already gone": {
			del: func(svc *server.Service, _ *memstore.Store, ctx context.Context, id session.SessionID) error {
				return svc.DeleteSessionForRetention(ctx, id)
			},
			lost: true, cause: apiaudit.DeletionRetention,
		},
	} {
		t.Run(name, func(t *testing.T) {
			buf := &auditBuffer{}
			rec := apiaudit.New(auditsink.New(buf, auditsink.Origin{}), apiaudit.Origin{}, nil)
			var store *memstore.Store
			svc := newIdentityBrokerService(t, newRecordingBroker(), mockllm.New(), func(cfg *server.Config) {
				store = cfg.Store.(*memstore.Store)
				cfg.LocalStorageMaintenanceSingleWriter = true
				cfg.Audit = rec
				if tc.lost {
					withLostDeletes(cfg)
				}
			})
			ctx := aliceContext(t)
			sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.del(svc, store, ctx, sess.ID); err != nil {
				t.Fatalf("delete: %v", err)
			}
			rec.Close(t.Context())
			var deleted []map[string]any
			for _, l := range buf.lines(t) {
				if l["type"] == apiaudit.TypeSessionDeleted {
					deleted = append(deleted, l)
				}
			}
			if len(deleted) != 1 {
				t.Fatalf("%d deletion records, want 1", len(deleted))
			}
			l := deleted[0]
			if field(l, "target", "name") != string(sess.ID) || field(l, "data", "incarnation") != string(sess.Incarnation()) ||
				field(l, "data", "kind") != string(sess.Kind) || field(l, "data", "cause") != tc.cause ||
				field(l, "data", "retention_reason") != nilIfEmpty(tc.reason) || field(l, "subjects", "owner_id") != brokerAlice.Subject {
				t.Fatalf("deletion record = %v, want %s (%s) of %s", l, tc.cause, tc.reason, sess.ID)
			}
			if sess.Incarnation() == "" {
				t.Fatal("the session has no incarnation to record")
			}
		})
	}
}
