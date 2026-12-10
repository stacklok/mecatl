package sessionruntime

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/resourcegroup"
	"github.com/stacklok/mecatl/engine/kernel/session"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

// TestSnapshotFailsWhenOwnershipContextEnded uses the zero Handle, whose Context
// is already canceled, to reach the lease-loss check without teardown racing it.
func TestSnapshotFailsWhenOwnershipContextEnded(t *testing.T) {
	limits := codec.Limits{MaxBytes: 4096, MaxStringBytes: 128, MaxByteStringBytes: 1024, MaxArrayElements: 16, MaxMapPairs: 16, MaxDepth: 8, MaxNodes: 512, MaxCollectionElements: 128}
	h, err := history.New(mem.NewUnfenced(), history.Policy{CommitLimits: limits, RetryWindow: 16, MaxPageBytes: limits.MaxBytes, MaxPageCommits: 2})
	if err != nil {
		t.Fatal(err)
	}
	policy := session.Policy{CommitLimits: limits, PayloadLimits: limits, MaxRecordsPerCommit: 16, SoftMaxRetainedRecords: 128, SoftMaxPayloadBytes: 32768, SoftMaxDecodedWork: 1 << 24, MaxRetainedRecords: 128, MaxPayloadBytes: 32768, MaxDecodedWork: 1 << 24}
	id := sessionid.NewSessionID()
	sess, err := session.New(h, id, session.Config{Policy: policy, InstanceID: 1, Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	r := &SessionRuntime{handle: &resourcegroup.Handle{}, sessionID: id, sess: sess}
	snap, err := r.Snapshot(context.Background())
	if !errors.Is(err, context.Canceled) || snap.SessionID() != (sessionid.SessionID{}) {
		t.Fatalf("Snapshot() = %v, %v; want zero, context.Canceled", snap.SessionID(), err)
	}
}
