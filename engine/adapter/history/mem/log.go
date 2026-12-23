package mem

import (
	"bytes"
	"context"
	"fmt"
	"math"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/history"
)

// --- Package-internal caller surface ---

// logStore holds append-only opaque commit logs keyed by resource ID. Callers
// own synchronization and must hold a read lock for observe/readEntries and a
// write lock for append. Accepted entries are immutable after acceptance, so
// readEntries slices may be materialized after releasing the lock.
type logStore struct {
	histories map[resourceid.ID][]history.ByteCommit
}

func newLogStore() logStore {
	return logStore{histories: make(map[resourceid.ID][]history.ByteCommit)}
}

// observe returns coherent head and ordinal evidence for id. Caller holds at
// least a read lock and has verified sequence >= 0.
func (l *logStore) observe(id resourceid.ID, sequence int64) history.Observation {
	return observeEntries(l.histories[id], sequence)
}

// append performs expected-head CAS and clones commit bytes only on acceptance.
// Caller holds a write lock and has validated expected, commit, and ctx.
func (l *logStore) append(ctx context.Context, id resourceid.ID, expected history.CommitRef, commit history.ByteCommit) (history.Observation, bool, error) {
	entries := l.histories[id]
	o := observeEntries(entries, commit.Ref.Sequence)
	if o.Head != expected {
		return o, false, nil
	}
	owned := bytes.Clone(commit.Bytes)
	if err := ctx.Err(); err != nil {
		return history.Observation{}, false, err
	}
	l.histories[id] = append(entries, history.ByteCommit{Ref: commit.Ref, Bytes: owned})
	return history.Observation{Head: commit.Ref, Commit: commit.Ref}, true, nil
}

// readEntries verifies both indexed boundaries and returns a three-index slice
// borrowing immutable accepted entries. Caller holds at least a read lock and
// has validated request.
func (l *logStore) readEntries(id resourceid.ID, request history.ByteReadRequest) ([]history.ByteCommit, error) {
	entries := l.histories[id]
	if len(entries) == 0 {
		return nil, history.ErrNotFound
	}
	if request.Through.Sequence > int64(len(entries)) || entries[request.Through.Sequence-1].Ref != request.Through {
		return nil, invalid("read endpoint is not accepted in history")
	}
	if request.After != (history.CommitRef{}) && entries[request.After.Sequence-1].Ref != request.After {
		return nil, invalid("read lower boundary is not accepted in history")
	}
	return entries[request.After.Sequence:request.Through.Sequence:request.Through.Sequence], nil
}

// materializeRead sizes the page and checks every byte/count cap before
// allocating or copying commit storage. Errors return nil output.
func materializeRead(ctx context.Context, entries []history.ByteCommit, request history.ByteReadRequest) ([]history.ByteCommit, error) {
	var page []history.ByteCommit

	remaining, count := request.MaxBytes, 0
	for _, e := range entries[:min(len(entries), request.MaxCommits)] {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(e.Bytes) > request.MaxCommitBytes {
			return nil, invalid("stored commit exceeds read byte cap")
		}
		if len(e.Bytes) > remaining {
			if count == 0 {
				return nil, history.PageTooSmallError{RequiredBytes: len(e.Bytes)}
			}
			break
		}
		remaining -= len(e.Bytes)
		count++
	}
	if count > 0 {
		page = make([]history.ByteCommit, count)
		for i, e := range entries[:count] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			page[i] = history.ByteCommit{Ref: e.Ref, Bytes: bytes.Clone(e.Bytes)}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return page, nil
}

// validateAppend validates append index metadata before lock acquisition or CAS.
func validateAppend(expected history.CommitRef, commit history.ByteCommit) error {
	if (expected != (history.CommitRef{}) && expected.Validate() != nil) || commit.Ref.Validate() != nil ||
		expected.Sequence == math.MaxInt64 || commit.Ref.Sequence != expected.Sequence+1 || len(commit.Bytes) == 0 {
		return invalid("invalid append metadata")
	}
	return nil
}

// validateByteReadRequest validates request bounds and boundary shapes before
// lock acquisition.
func validateByteReadRequest(request history.ByteReadRequest) error {
	if (request.After != (history.CommitRef{}) && request.After.Validate() != nil) ||
		request.Through.Validate() != nil || request.After.Sequence > request.Through.Sequence ||
		(request.After.Sequence == request.Through.Sequence && request.After != request.Through) ||
		request.MaxBytes <= 0 || request.MaxCommits <= 0 || request.MaxCommitBytes <= 0 {
		return invalid("invalid byte read request")
	}
	return nil
}

// checkScope validates public byte operations before map access or allocation.
func checkScope(ctx context.Context, id resourceid.ID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == (resourceid.ID{}) {
		return invalid("history ID must be set")
	}
	return nil
}

// invalid adds constant context without exposing caller-provided values.
// history.ErrInvalid and groupstorage.ErrInvalid are the same sentinel.
func invalid(reason string) error { return fmt.Errorf("%w: %s", history.ErrInvalid, reason) }

// --- File-private helpers ---

// observeEntries reads head and requested ordinal from an immutable entry slice
// whose one-based positions are its sequences.
func observeEntries(entries []history.ByteCommit, sequence int64) history.Observation {
	var o history.Observation
	if len(entries) > 0 {
		o.Head = entries[len(entries)-1].Ref
		if sequence > 0 && sequence <= int64(len(entries)) {
			o.Commit = entries[sequence-1].Ref
		}
	}
	return o
}
