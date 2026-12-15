package mem

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
	"github.com/stacklok/mecatl/engine/kernel/history"
	groupid "github.com/stacklok/mecatl/engine/kernel/resourcegroup/id"
)

// precheckedContext snapshots the initial backend context check before signaling.
// With the mutex held, cancellation then precedes any locked state access.
type precheckedContext struct {
	context.Context
	once    sync.Once
	checked chan struct{}
}

func (c *precheckedContext) Err() error {
	err := c.Context.Err()
	c.once.Do(func() { close(c.checked) })
	return err
}

func TestCancellationAfterInitialBackendCheck(t *testing.T) {
	id := resourceid.New("FOO")
	encoded := []byte{0x42, 0xff, 0} // Complete schema-independent DRISL byte string.
	cid := contentid.Sum(encoded)
	root := history.ByteCommit{Ref: history.CommitRef{Sequence: 1, CID: cid}, Bytes: encoded}
	// Backend retains complete DRISL items opaquely; only the successor's index
	// metadata matters here.
	second := history.ByteCommit{Ref: history.CommitRef{Sequence: 2, CID: cid}, Bytes: []byte{1}}

	runSuite := func(t *testing.T, backend history.Backend, lock, unlock func()) {
		t.Helper()
		if got, err := backend.Append(context.Background(), id, history.CommitRef{}, root); err != nil || got != (history.Observation{Head: root.Ref, Commit: root.Ref}) {
			t.Fatalf("seed append = %+v, %v", got, err)
		}
		for _, operation := range []string{"Observe", "Append", "Read"} {
			t.Run(operation, func(t *testing.T) {
				base, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx := &precheckedContext{Context: base, checked: make(chan struct{})}
				done := make(chan struct{})
				lock()
				go func() {
					defer close(done)
					switch operation {
					case "Observe":
						got, err := backend.Observe(ctx, id, 1)
						if !errors.Is(err, context.Canceled) || got != (history.Observation{}) {
							t.Errorf("observe = %+v, %v", got, err)
						}
					case "Append":
						got, err := backend.Append(ctx, id, root.Ref, second)
						if !errors.Is(err, context.Canceled) || got != (history.Observation{}) {
							t.Errorf("append = %+v, %v", got, err)
						}
					case "Read":
						got, err := backend.Read(ctx, id, history.ByteReadRequest{ReadRequest: history.ReadRequest{Through: root.Ref, MaxCommits: 1}, MaxBytes: 1024, MaxCommitBytes: 1024})
						if !errors.Is(err, context.Canceled) || got != nil {
							t.Errorf("read = %+v, %v", got, err)
						}
					}
				}()
				<-ctx.checked
				cancel()
				unlock()
				<-done
				if got, err := backend.Observe(context.Background(), id, 2); err != nil || got != (history.Observation{Head: root.Ref}) {
					t.Fatalf("canceled operation changed history: %+v, %v", got, err)
				}
			})
		}
	}

	t.Run("Unfenced", func(t *testing.T) {
		backend := NewUnfenced()
		runSuite(t, backend, backend.mu.Lock, backend.mu.Unlock)
	})
	t.Run("Bound", func(t *testing.T) {
		store := New(func() time.Time { return time.Unix(1_000_000, 0) })
		gb, err := store.OpenGroup(context.Background(), groupid.NewGroupID())
		if err != nil {
			t.Fatal(err)
		}
		gen, err := gb.Claim(context.Background(), groupstorage.NewAcquisitionID(), time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		// Cancellation after initial check on a root append must not index membership.
		t.Run("RootAppend", func(t *testing.T) {
			rootID := resourceid.New("SES")
			bound := gb.Bind(gen, rootID)
			base, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx := &precheckedContext{Context: base, checked: make(chan struct{})}
			done := make(chan struct{})
			store.mu.Lock()
			go func() {
				defer close(done)
				got, err := bound.Append(ctx, rootID, history.CommitRef{}, root)
				if !errors.Is(err, context.Canceled) || got != (history.Observation{}) {
					t.Errorf("canceled root append = %+v, %v", got, err)
				}
			}()
			<-ctx.checked
			cancel()
			store.mu.Unlock()
			<-done
			if gid, err := store.LookupGroup(context.Background(), rootID); !errors.Is(err, groupstorage.ErrNotFound) || gid != (groupid.GroupID{}) {
				t.Fatalf("canceled root append indexed membership: %v, %v", gid, err)
			}
		})
		runSuite(t, gb.Bind(gen, id), store.mu.Lock, store.mu.Unlock)
	})
}
