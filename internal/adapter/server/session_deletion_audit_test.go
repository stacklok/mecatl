package server_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/toolhive-core/audit"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/apiaudit"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
	"github.com/stacklok/mecatl/internal/sessionretention"
)

// TestEveryDeletionPathRecordsItsCause pins that each path that deletes a
// host session records the deletion with the session, its incarnation, and
// why. A reference to the session's transcript then leads to that record, not
// to nothing. A delete that finds the record already gone lost a race to
// another path, which recorded the deletion and its cause, so it records
// nothing: one deletion never carries two causes.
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
			if tc.lost {
				if len(deleted) != 0 {
					t.Fatalf("a delete that lost the race recorded %v", deleted)
				}
				return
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

// TestRetentionRecordsEachSweptKindWithItsReason pins that helper and
// scheduled-run sessions the retention planner selects, by age or by count,
// are recorded deleted with their kind and the planner's reason, and with no
// API request, since the sweep serves none.
func TestRetentionRecordsEachSweptKindWithItsReason(t *testing.T) {
	buf := &auditBuffer{}
	rec := apiaudit.New(auditsink.New(buf, auditsink.Origin{}), apiaudit.Origin{}, nil)
	var store *memstore.Store
	svc := newIdentityBrokerService(t, newRecordingBroker(), mockllm.New(), func(cfg *server.Config) {
		store = cfg.Store.(*memstore.Store)
		cfg.LocalStorageMaintenanceSingleWriter = true
		cfg.Audit = rec
	})
	ref := session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}
	old := time.Unix(1, 0)
	helper, err := session.NewSubagent("child-old", session.ModeDefault, ref, session.Limits{}, old, "main-1", session.NewIncarnationID(), "toolu_delegate")
	if err != nil {
		t.Fatal(err)
	}
	sched := []*session.Session{}
	for _, id := range []session.SessionID{"sched--a", "sched--b"} {
		s, err := session.NewScheduled(id, session.ModeDefault, ref, session.Limits{}, time.Now(), "nightly", "", "")
		if err != nil {
			t.Fatal(err)
		}
		sched = append(sched, s)
	}
	for _, s := range append([]*session.Session{helper}, sched...) {
		if err := s.RestoreLabels(brokerAlice, session.Authority{}); err != nil {
			t.Fatal(err)
		}
		if err := store.Save(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	page, err := store.PageSessionMetadata(t.Context(), port.SessionMetadataPageRequest{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	plan := sessionretention.Plan(page.Sessions, sessionretention.Policy{ChildMaxAge: time.Hour, ScheduledMaxCount: 1},
		sessionretention.Scope{}, sessionretention.RuntimeProtection{}, time.Now().Add(48*time.Hour))
	if len(plan.Eligible) != 2 {
		t.Fatalf("the planner selected %+v (protected %+v), want the old helper and one scheduled run", plan.Eligible, plan.Protected)
	}
	want := map[string]string{}
	for _, item := range plan.Eligible {
		want[string(item.ID)] = item.Reason
		if err := svc.DeleteSessionForRetentionCandidate(t.Context(), item.Metadata, item.Reason); err != nil {
			t.Fatalf("delete %s: %v", item.ID, err)
		}
	}
	if want["child-old"] != sessionretention.ReasonAge {
		t.Fatalf("planner reasons %v, want the helper selected by age", want)
	}
	rec.Close(t.Context())
	kinds := map[string]string{"child-old": string(session.SessionKindSubagent), "sched--a": string(session.SessionKindScheduled), "sched--b": string(session.SessionKindScheduled)}
	got := 0
	for _, l := range buf.lines(t) {
		if l["type"] != apiaudit.TypeSessionDeleted {
			continue
		}
		got++
		id, _ := field(l, "target", "name").(string)
		reason, ok := want[id]
		if !ok || field(l, "data", "kind") != kinds[id] || field(l, "data", "cause") != apiaudit.DeletionRetention ||
			field(l, "data", "retention_reason") != reason || field(l, "data", "api_request") != nil {
			t.Errorf("deletion record %v, want %s deleted by retention (%s) with no API request", l, id, reason)
		}
	}
	if got != len(want) {
		t.Fatalf("%d deletion records, want %d", got, len(want))
	}
}

// stalledAuditWriter holds every write until release is closed.
type stalledAuditWriter struct{ release chan struct{} }

func (w stalledAuditWriter) AppendEvent(ctx context.Context, _ *audit.AuditEvent) error {
	select {
	case <-w.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestADeleteNeverWaitsOnTheAuditDestination pins that a delete finishes
// while the audit destination is stalled and the recorder's queue is full:
// the deletion record is dropped and reported, and the delete is not held
// back for it.
func TestADeleteNeverWaitsOnTheAuditDestination(t *testing.T) {
	w := stalledAuditWriter{release: make(chan struct{})}
	diag := &recordingDiagnostics{}
	rec := apiaudit.New(w, apiaudit.Origin{}, diag)
	released := false
	release := func() {
		if !released {
			released = true
			close(w.release)
		}
	}
	t.Cleanup(release)
	svc := newIdentityBrokerService(t, newRecordingBroker(), mockllm.New(), func(cfg *server.Config) {
		cfg.LocalStorageMaintenanceSingleWriter = true
		cfg.Audit = rec
	})
	ctx := aliceContext(t)
	sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatal(err)
	}
	// Far more than the queue holds, so it is full whatever its size.
	for range 4096 {
		rec.APIRequest(apiaudit.Request{Outcome: audit.OutcomeSuccess})
	}
	done := make(chan error, 1)
	go func() { done <- svc.DeleteSession(ctx, sess.ID) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("delete: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the delete waited on a stalled audit destination")
	}
	if _, err := svc.GetSession(ctx, sess.ID); !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("after the delete, GetSession = %v, want not found", err)
	}
	if !diag.contains(apiaudit.TypeSessionDeleted) {
		t.Fatal("the dropped deletion record was not reported")
	}
	release()
	rec.Close(t.Context())
}
