package runtimetest

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stacklok/mecatl/kernel/adapter/history/mem"
	"github.com/stacklok/mecatl/kernel/groupstorage"
	"github.com/stacklok/mecatl/kernel/history"
	resourceid "github.com/stacklok/mecatl/kernel/id"
	groupid "github.com/stacklok/mecatl/kernel/resourcegroup/id"
)

// RecordingStore wraps an in-memory group store to capture the canonical bytes
// of every history append for credential-leak inspection, and can reject
// appends to prove a cold load is read-only. It is safe for concurrent use;
// construct it with [NewRecordingStore].
type RecordingStore struct {
	store    *mem.Store
	readOnly atomic.Bool

	mu        sync.Mutex
	attempted [][]byte
	commits   [][]byte
}

// NewRecordingStore returns a RecordingStore over a fresh in-memory store whose
// lease expiry follows now, so each test controls lease time explicitly. A nil
// now defaults to [WallClock] time.
func NewRecordingStore(now func() time.Time) *RecordingStore {
	if now == nil {
		now = WallClock{}.Now
	}
	return &RecordingStore{store: mem.New(now)}
}

// Resolve opens gid in the underlying store with a backend whose bound history
// backends record appends. Pass it as resourcegroup.ManagerConfig.ResolveStorage.
func (r *RecordingStore) Resolve(ctx context.Context, gid groupid.GroupID) (groupstorage.Backend, error) {
	b, err := r.store.OpenGroup(ctx, gid)
	if err != nil {
		return nil, err
	}
	return &recordingGroupBackend{Backend: b, rec: r}, nil
}

// SetReadOnly toggles whether every subsequent append is rejected before
// reaching the underlying store. Rejected appends still count as attempts.
func (r *RecordingStore) SetReadOnly(ro bool) { r.readOnly.Store(ro) }

// AttemptCount returns the number of appends attempted, including read-only
// rejections and conflicting appends.
func (r *RecordingStore) AttemptCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.attempted)
}

// CommitCount returns the number of accepted appends.
func (r *RecordingStore) CommitCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.commits)
}

// AllCommittedBytes returns copies of the canonical bytes of every accepted
// append, in order.
func (r *RecordingStore) AllCommittedBytes() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneAll(r.commits)
}

// AllAttemptedBytes returns copies of the canonical bytes of every attempted
// append, in order, including rejected, read-only, and conflicting ones.
func (r *RecordingStore) AllAttemptedBytes() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneAll(r.attempted)
}

// ContainsCommitted reports whether any accepted append's bytes contain
// needle. An empty needle never matches.
func (r *RecordingStore) ContainsCommitted(needle string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _, ok := findSecret(r.commits, needle)
	return ok
}

// ContainsAttempted reports whether any attempted append's bytes contain
// needle, including appends that were rejected. An empty needle never matches.
func (r *RecordingStore) ContainsAttempted(needle string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _, ok := findSecret(r.attempted, needle)
	return ok
}

// --- File-private recording backends and helpers ---

type recordingGroupBackend struct {
	groupstorage.Backend
	rec *RecordingStore
}

func (b *recordingGroupBackend) Bind(gen groupstorage.Generation, id resourceid.ID) history.Backend {
	return &recordingHistoryBackend{Backend: b.Backend.Bind(gen, id), rec: b.rec}
}

type recordingHistoryBackend struct {
	history.Backend
	rec *RecordingStore
}

// Append records the attempt before the read-only check so rejected appends
// remain visible to leak scans, and records the commit only when accepted.
func (b *recordingHistoryBackend) Append(ctx context.Context, id resourceid.ID, expected history.CommitRef, c history.ByteCommit) (history.Observation, error) {
	b.rec.mu.Lock()
	b.rec.attempted = append(b.rec.attempted, bytes.Clone(c.Bytes))
	b.rec.mu.Unlock()
	if b.rec.readOnly.Load() {
		return history.Observation{}, errors.New("read-only backend: append forbidden")
	}
	obs, err := b.Backend.Append(ctx, id, expected, c)
	if err == nil && obs.Commit == c.Ref {
		b.rec.mu.Lock()
		b.rec.commits = append(b.rec.commits, bytes.Clone(c.Bytes))
		b.rec.mu.Unlock()
	}
	return obs, err
}

func cloneAll(in [][]byte) [][]byte {
	out := make([][]byte, len(in))
	for i, b := range in {
		out[i] = bytes.Clone(b)
	}
	return out
}
