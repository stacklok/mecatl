package runtimetest

import (
	"context"
	"testing"
	"time"

	"github.com/stacklok/mecatl/kernel/contentid"
	"github.com/stacklok/mecatl/kernel/groupstorage"
	"github.com/stacklok/mecatl/kernel/history"
	resourceid "github.com/stacklok/mecatl/kernel/id"
	groupid "github.com/stacklok/mecatl/kernel/resourcegroup/id"
)

// storeFixture binds a history backend for one resource to a claimed group.
type storeFixture struct {
	store *RecordingStore
	hist  history.Backend
	id    resourceid.ID
}

func newStoreFixture(t *testing.T) storeFixture {
	t.Helper()
	ctx := context.Background()
	store := NewRecordingStore(nil)
	gb, err := store.Resolve(ctx, groupid.NewGroupID())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	gen, err := gb.Claim(ctx, groupstorage.NewAcquisitionID(), time.Minute)
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	id := resourceid.New("FOO")
	return storeFixture{store: store, hist: gb.Bind(gen, id), id: id}
}

func (f storeFixture) append(t *testing.T, seq int64, expected history.CommitRef, payload string) (history.Observation, history.ByteCommit, error) {
	t.Helper()
	b := []byte(payload)
	c := history.ByteCommit{Ref: history.CommitRef{Sequence: seq, CID: contentid.Sum(b)}, Bytes: b}
	obs, err := f.hist.Append(context.Background(), f.id, expected, c)
	return obs, c, err
}

func TestRecordingStoreAcceptedAppend(t *testing.T) {
	f := newStoreFixture(t)
	if _, _, err := f.append(t, 1, history.CommitRef{}, "accepted-bytes"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	s := f.store
	if s.AttemptCount() != 1 || s.CommitCount() != 1 {
		t.Fatalf("attempts=%d commits=%d, want 1, 1", s.AttemptCount(), s.CommitCount())
	}
	for name, got := range map[string][][]byte{"committed": s.AllCommittedBytes(), "attempted": s.AllAttemptedBytes()} {
		if len(got) != 1 || string(got[0]) != "accepted-bytes" {
			t.Fatalf("%s bytes = %q", name, got)
		}
	}
	if !s.ContainsCommitted("accepted") || !s.ContainsAttempted("accepted") {
		t.Fatal("accepted bytes not found by Contains*")
	}
	if s.ContainsCommitted("absent") || s.ContainsAttempted("absent") {
		t.Fatal("Contains* matched absent needle")
	}
}

func TestRecordingStoreReadOnlyRejectsAppend(t *testing.T) {
	f := newStoreFixture(t)
	f.store.SetReadOnly(true)
	if _, _, err := f.append(t, 1, history.CommitRef{}, "rejected-bytes"); err == nil {
		t.Fatal("read-only Append succeeded")
	}
	s := f.store
	if s.AttemptCount() != 1 || s.CommitCount() != 0 {
		t.Fatalf("attempts=%d commits=%d, want 1, 0", s.AttemptCount(), s.CommitCount())
	}
	if !s.ContainsAttempted("rejected") || len(s.AllAttemptedBytes()) != 1 {
		t.Fatal("rejected bytes missing from attempted")
	}
	if s.ContainsCommitted("rejected") || len(s.AllCommittedBytes()) != 0 {
		t.Fatal("rejected bytes recorded as committed")
	}

	// Toggling back off lets appends through again.
	f.store.SetReadOnly(false)
	if _, _, err := f.append(t, 1, history.CommitRef{}, "later-bytes"); err != nil {
		t.Fatalf("Append after SetReadOnly(false): %v", err)
	}
	if s.CommitCount() != 1 || s.AttemptCount() != 2 {
		t.Fatalf("attempts=%d commits=%d, want 2, 1", s.AttemptCount(), s.CommitCount())
	}
}

func TestRecordingStoreConflictingAppendIsAttemptedOnly(t *testing.T) {
	f := newStoreFixture(t)
	if _, _, err := f.append(t, 1, history.CommitRef{}, "first-bytes"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	// A second root at the same expected head loses the CAS.
	obs, c, err := f.append(t, 1, history.CommitRef{}, "conflict-bytes")
	if err == nil && obs.Commit == c.Ref {
		t.Fatalf("conflicting Append was accepted: %+v", obs)
	}
	s := f.store
	if s.AttemptCount() != 2 || s.CommitCount() != 1 {
		t.Fatalf("attempts=%d commits=%d, want 2, 1", s.AttemptCount(), s.CommitCount())
	}
	if !s.ContainsAttempted("conflict") || s.ContainsCommitted("conflict") {
		t.Fatal("conflicting bytes must be attempted but not committed")
	}
}

func TestRecordingStoreReturnsDefensiveClones(t *testing.T) {
	f := newStoreFixture(t)
	if _, _, err := f.append(t, 1, history.CommitRef{}, "stable-bytes"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	for name, read := range map[string]func() [][]byte{
		"committed": f.store.AllCommittedBytes,
		"attempted": f.store.AllAttemptedBytes,
	} {
		got := read()
		got[0][0] = 'X'
		got = append(got[:0], []byte("replaced"))
		if again := read(); len(again) != 1 || string(again[0]) != "stable-bytes" {
			t.Fatalf("%s bytes mutated through returned slice: %q (%q)", name, again, got)
		}
	}
}

func TestRecordingStoreCapturesCallerBuffer(t *testing.T) {
	f := newStoreFixture(t)
	b := []byte("caller-bytes")
	c := history.ByteCommit{Ref: history.CommitRef{Sequence: 1, CID: contentid.Sum(b)}, Bytes: b}
	if _, err := f.hist.Append(context.Background(), f.id, history.CommitRef{}, c); err != nil {
		t.Fatalf("Append: %v", err)
	}
	b[0] = 'X'
	if !f.store.ContainsCommitted("caller-bytes") {
		t.Fatal("recorded bytes alias the caller's buffer")
	}
}

func TestRecordingStoreEmptyNeedleNeverMatches(t *testing.T) {
	f := newStoreFixture(t)
	if _, _, err := f.append(t, 1, history.CommitRef{}, "some-bytes"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if f.store.ContainsCommitted("") || f.store.ContainsAttempted("") {
		t.Fatal("empty needle matched")
	}
}

func TestNewRecordingStoreNilClockDefaults(t *testing.T) {
	s := NewRecordingStore(nil)
	b, err := s.Resolve(context.Background(), groupid.NewGroupID())
	if err != nil {
		t.Fatalf("Resolve with nil clock: %v", err)
	}
	if _, err := b.Claim(context.Background(), groupstorage.NewAcquisitionID(), time.Second); err != nil {
		t.Fatalf("Claim with defaulted clock: %v", err)
	}
}
