package serverintegration

import (
	"context"
	"testing"

	"github.com/stacklok/mecatl/adapters/jsonlstore"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// TestCallerIdentity_Scenario3_OwnerRecordedAndListed pins AC3.1: a session
// created under a verified principal records that principal as its owner — on
// the returned aggregate, on the persisted snapshot re-Loaded from the store,
// and on the ListSessions row. The row is asserted on BOTH listing paths in ONE
// test (jsonlstore implements port.MetaLister → the cheap fast path that skips
// Load; memstore does not → the Load-per-row slow path), because an
// empty-on-fast-path divergence is the recurring per-path bug class this AC
// names.
func TestCallerIdentity_Scenario3_OwnerRecordedAndListed(t *testing.T) {
	ctx := session.WithPrincipal(context.Background(), alice)

	stores := map[string]func(t *testing.T) port.SessionStore{
		"MetaLister fast path (jsonlstore)": func(t *testing.T) port.SessionStore {
			st, err := jsonlstore.New(t.TempDir())
			if err != nil {
				t.Fatalf("jsonlstore: %v", err)
			}
			return st
		},
		"Load-per-row slow path (memstore)": func(*testing.T) port.SessionStore {
			return memstore.New()
		},
	}

	for name, mk := range stores {
		t.Run(name, func(t *testing.T) {
			store := mk(t)
			svc := newServiceWithStore(t, store)

			sess, err := svc.CreateSession(ctx, session.ModeDefault, session.Limits{MaxTurns: 3})
			if err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			if got := ownerOf(sess.Owner); got != *alice {
				t.Fatalf("created session owner = %+v, want %+v", got, *alice)
			}

			// The persisted snapshot names her: re-Load straight from the store
			// (not the Service cache) so this is the durable record, not memory.
			loaded, err := store.Load(ctx, sess.ID)
			if err != nil {
				t.Fatalf("store.Load: %v", err)
			}
			if got := ownerOf(loaded.Owner); got != *alice {
				t.Errorf("persisted snapshot owner = %+v, want %+v", got, *alice)
			}

			rows, err := svc.ListSessions(ctx)
			if err != nil {
				t.Fatalf("ListSessions: %v", err)
			}
			if got := ownerOf(rowFor(t, rows, sess.ID).Owner); got != *alice {
				t.Errorf("ListSessions row owner = %+v, want %+v", got, *alice)
			}
		})
	}
}

// TestCallerIdentity_Scenario3_ListRowOwnerIsDisplayOnly pins AC3.5: the owner
// on the list row is DISPLAY only. A request bearing Bob's principal still
// lists Alice's session — this plan accepts and threads identity, it does not
// enforce isolation (that is the isolation track's, #368). Asserted on BOTH
// listing paths so a filter cannot be smuggled into one of them.
func TestCallerIdentity_Scenario3_ListRowOwnerIsDisplayOnly(t *testing.T) {
	for name, mk := range map[string]func(t *testing.T) port.SessionStore{
		"MetaLister fast path (jsonlstore)": func(t *testing.T) port.SessionStore {
			st, err := jsonlstore.New(t.TempDir())
			if err != nil {
				t.Fatalf("jsonlstore: %v", err)
			}
			return st
		},
		"Load-per-row slow path (memstore)": func(*testing.T) port.SessionStore {
			return memstore.New()
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := mk(t)
			svc := newServiceWithStore(t, store)

			aliceSess, err := svc.CreateSession(session.WithPrincipal(context.Background(), alice), session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatalf("CreateSession (alice): %v", err)
			}
			bobSess, err := svc.CreateSession(session.WithPrincipal(context.Background(), bob), session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatalf("CreateSession (bob): %v", err)
			}
			unowned, err := svc.CreateSession(context.Background(), session.ModeDefault, session.Limits{})
			if err != nil {
				t.Fatalf("CreateSession (unowned): %v", err)
			}

			// Bob lists. He sees ALL three rows, each naming its own owner.
			rows, err := svc.ListSessions(session.WithPrincipal(context.Background(), bob))
			if err != nil {
				t.Fatalf("ListSessions: %v", err)
			}
			if len(rows) != 3 {
				t.Fatalf("Bob's ListSessions returned %d rows, want 3 (display only — no filtering)", len(rows))
			}
			if got := ownerOf(rowFor(t, rows, aliceSess.ID).Owner); got != *alice {
				t.Errorf("Alice's row owner = %+v, want %+v", got, *alice)
			}
			if got := ownerOf(rowFor(t, rows, bobSess.ID).Owner); got != *bob {
				t.Errorf("Bob's row owner = %+v, want %+v", got, *bob)
			}
			if r := rowFor(t, rows, unowned.ID); r.Owner != nil {
				t.Errorf("unowned row owner = %+v, want nil", *r.Owner)
			}
		})
	}
}
