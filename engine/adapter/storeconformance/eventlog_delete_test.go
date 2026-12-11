package storeconformance

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// hostStore is a store a host could write against the documented contract: it is
// the session store and the event log in one value, and Delete removes the
// events with the snapshot. That is the shape the event-log case runs against.
type hostStore struct {
	*memstore.Store
	*memstore.EventLog
	// leaky makes Delete forget the contract: the snapshot goes, the events stay.
	leaky bool
}

func newHostStore(leaky bool) *hostStore {
	return &hostStore{Store: memstore.New(), EventLog: memstore.NewEventLog(), leaky: leaky}
}

func (h *hostStore) Delete(ctx context.Context, id session.SessionID) error {
	if err := h.Store.Delete(ctx, id); err != nil {
		return err
	}
	if h.leaky {
		return nil
	}
	return h.DeleteEvents(ctx, id)
}

func (h *hostStore) DeleteSessionIfUnchanged(ctx context.Context, expected port.SessionDiscoveryMeta) (bool, error) {
	deleted, err := h.Store.DeleteSessionIfUnchanged(ctx, expected)
	if deleted && !h.leaky {
		err = errors.Join(err, h.DeleteEvents(ctx, expected.ID))
	}
	return deleted, err
}

// TestHostStoreThatRemovesItsEventsPassesTheSuite proves a store written against
// the documented contract passes the Delete cases of both suites.
func TestHostStoreThatRemovesItsEventsPassesTheSuite(t *testing.T) {
	newStore := func(*testing.T) port.SessionStore { return newHostStore(false) }
	RunPrunable(t, newStore)
	RunConditionalPrunable(t, newStore)
}

// TestStoreThatKeepsItsEventsFailsWithTheContract proves the check fails for a
// store that is also the event log and leaves the events behind, and that the
// message names the contract the author must meet.
func TestStoreThatKeepsItsEventsFailsWithTheContract(t *testing.T) {
	ctx := context.Background()
	const gone, kept session.SessionID = "gone", "kept"
	for _, tc := range []struct {
		name string
		leak bool
	}{{"keeps events", true}, {"removes events", false}} {
		t.Run(tc.name, func(t *testing.T) {
			st := newHostStore(tc.leak)
			for _, id := range []session.SessionID{gone, kept} {
				if err := st.Save(ctx, newSession(id)); err != nil {
					t.Fatalf("Save(%q): %v", id, err)
				}
			}
			if err := plantEvents(ctx, st, gone, kept); err != nil {
				t.Fatal(err)
			}
			if err := st.Delete(ctx, gone); err != nil {
				t.Fatalf("Delete: %v", err)
			}
			err := checkEventsRemoved(ctx, st, st, gone, kept, "Delete")
			if !tc.leak {
				if err != nil {
					t.Fatalf("a store that removes its events failed the check: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("a store that leaves the events behind passed the check")
			}
			for _, want := range []string{"2 event(s) behind", "port.EventLog", "port.PrunableStore contract"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("failure %q does not name %q", err, want)
				}
			}
		})
	}
}

// TestCheckEventsRemovedFailsWhenSiblingEventsGoToo guards the other direction:
// a Delete that wipes every session's events is as wrong as one that wipes none.
func TestCheckEventsRemovedFailsWhenSiblingEventsGoToo(t *testing.T) {
	ctx := context.Background()
	st := newHostStore(false)
	if err := plantEvents(ctx, st, "gone"); err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	// "kept" has no events at all, as if a Delete had removed them with the rest.
	err := checkEventsRemoved(ctx, st, st, "gone", "kept", "Delete")
	if err == nil || !strings.Contains(err.Error(), "unrelated session") {
		t.Fatalf("check = %v, want a failure naming the unrelated session", err)
	}
}
