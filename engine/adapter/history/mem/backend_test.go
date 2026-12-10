package mem_test

import (
	"bytes"
	"context"
	"errors"
	"math"
	"sync"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/history/mem"
	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/history/format"
)

func policy() history.Policy {
	return history.Policy{
		CommitLimits: codec.Limits{MaxBytes: 4096, MaxArrayElements: 4, MaxStringBytes: 32, MaxByteStringBytes: 2048, MaxMapPairs: 8, MaxDepth: 8, MaxNodes: 128, MaxCollectionElements: 64},
		RetryWindow:  2, MaxPageBytes: 16384, MaxPageCommits: 16,
	}
}

func TestPolicyValidationAndCopy(t *testing.T) {
	for _, mutate := range []func(*history.Policy){
		func(p *history.Policy) { p.CommitLimits.MaxBytes = 0 },
		func(p *history.Policy) { p.CommitLimits.MaxArrayElements = -1 },
		func(p *history.Policy) { p.CommitLimits.MaxStringBytes = 0 },
		func(p *history.Policy) { p.CommitLimits.MaxByteStringBytes = 0 },
		func(p *history.Policy) { p.RetryWindow = 0 },
		func(p *history.Policy) { p.MaxPageBytes = 0 },
		func(p *history.Policy) { p.MaxPageCommits = -1 },
	} {
		p := policy()
		mutate(&p)
		if s, err := history.New(mem.NewUnfenced(), p); s != nil || !errors.Is(err, history.ErrInvalid) {
			t.Fatalf("invalid policy returned %v, %v", s, err)
		}
	}
	if s, err := history.New(nil, policy()); s != nil || !errors.Is(err, history.ErrInvalid) {
		t.Fatalf("nil backend returned %v, %v", s, err)
	}
	p := policy()
	p.MaxPageCommits, p.MaxPageBytes, p.RetryWindow = math.MaxInt, math.MaxInt, math.MaxInt64
	s, err := history.New(mem.NewUnfenced(), p)
	if err != nil {
		t.Fatal(err)
	}
	p.CommitLimits.MaxBytes = 1
	p.MaxPageBytes, p.MaxPageCommits, p.RetryWindow = 1, 1, 1
	id := resourceid.New("FOO")
	c := format.Commit{FormatVersion: 1, Timestamp: 0, InstanceID: 1, HistoryID: &id, Sequence: 1,
		Records: []format.Record{{Timestamp: 0, Kind: "opaque", KindVersion: 7, Payload: []byte("tiny")}},
	}
	data, err := codec.Encode(c, policy().CommitLimits)
	if err != nil {
		t.Fatal(err)
	}
	ref := history.CommitRef{Sequence: 1, CID: contentid.Sum(data)}
	got, err := s.Append(context.Background(), id, c)
	if err != nil || got != (history.Resolution{Status: history.StatusAccepted, Proposal: ref, Head: ref}) {
		t.Fatalf("append with copied policy = %+v, %v", got, err)
	}
	page, err := s.Read(context.Background(), id, history.ReadRequest{Through: ref, MaxCommits: math.MaxInt})
	if err != nil || len(page.Commits) != 1 || !page.Commits[0].Commit.Equal(c) || page.Commits[0].Ref != ref {
		t.Fatalf("copied policy/tiny result = %+v, %v", page, err)
	}
}

func TestUnfencedBackend(t *testing.T) {
	ctx := context.Background()
	b := mem.NewUnfenced()
	id, otherID := resourceid.New("FOO"), resourceid.New("SES")
	rootRef := history.CommitRef{Sequence: 1, CID: contentid.Sum([]byte("root"))}
	secondRef := history.CommitRef{Sequence: 2, CID: contentid.Sum([]byte("second"))}
	otherRef := history.CommitRef{Sequence: 1, CID: contentid.Sum([]byte("other"))}

	// Zero ID, negative sequence, and absent Read fail before mutating state.
	if got, err := b.Observe(ctx, resourceid.ID{}, 0); !errors.Is(err, history.ErrInvalid) || got != (history.Observation{}) {
		t.Fatalf("zero ID Observe = %+v, %v", got, err)
	}
	if got, err := b.Observe(ctx, id, -1); !errors.Is(err, history.ErrInvalid) || got != (history.Observation{}) {
		t.Fatalf("negative Observe = %+v, %v", got, err)
	}
	if got, err := b.Observe(ctx, id, 1); err != nil || got != (history.Observation{}) {
		t.Fatalf("absent Observe = %+v, %v", got, err)
	}
	if got, err := b.Append(ctx, resourceid.ID{}, history.CommitRef{}, history.ByteCommit{Ref: rootRef, Bytes: []byte{1}}); !errors.Is(err, history.ErrInvalid) || got != (history.Observation{}) {
		t.Fatalf("zero ID Append = %+v, %v", got, err)
	}
	if got, err := b.Read(ctx, resourceid.ID{}, history.ByteReadRequest{ReadRequest: history.ReadRequest{Through: rootRef, MaxCommits: 1}, MaxBytes: 16, MaxCommitBytes: 16}); !errors.Is(err, history.ErrInvalid) || got != nil {
		t.Fatalf("zero ID Read = %+v, %v", got, err)
	}
	if got, err := b.Read(ctx, id, history.ByteReadRequest{ReadRequest: history.ReadRequest{Through: rootRef, MaxCommits: 1}, MaxBytes: 16, MaxCommitBytes: 16}); !errors.Is(err, history.ErrNotFound) || got != nil {
		t.Fatalf("absent Read = %+v, %v", got, err)
	}

	// Invalid append metadata is rejected before CAS.
	for _, tc := range []struct {
		name     string
		expected history.CommitRef
		commit   history.ByteCommit
	}{
		{"non-1 root", history.CommitRef{}, history.ByteCommit{Ref: secondRef, Bytes: []byte{1}}},
		{"zero-CID commit", history.CommitRef{}, history.ByteCommit{Ref: history.CommitRef{Sequence: 1}, Bytes: []byte{1}}},
		{"empty bytes", history.CommitRef{}, history.ByteCommit{Ref: rootRef}},
		{"overflow expected", history.CommitRef{Sequence: math.MaxInt64, CID: rootRef.CID}, history.ByteCommit{Ref: rootRef, Bytes: []byte{1}}},
		{"zero-CID expected", history.CommitRef{Sequence: 1}, history.ByteCommit{Ref: secondRef, Bytes: []byte{1}}},
	} {
		if got, err := b.Append(ctx, id, tc.expected, tc.commit); !errors.Is(err, history.ErrInvalid) || got != (history.Observation{}) {
			t.Fatalf("%s Append = %+v, %v", tc.name, got, err)
		}
	}

	// Non-root append to absent history returns zero CAS miss.
	if got, err := b.Append(ctx, id, rootRef, history.ByteCommit{Ref: secondRef, Bytes: []byte{2}}); err != nil || got != (history.Observation{}) {
		t.Fatalf("absent non-root Append = %+v, %v", got, err)
	}

	// Accept root and successor across independent histories, verifying byte ownership.
	input := []byte{0xff, 1, 2, 3}
	original := bytes.Clone(input)
	if got, err := b.Append(ctx, id, history.CommitRef{}, history.ByteCommit{Ref: rootRef, Bytes: input}); err != nil || got != (history.Observation{Head: rootRef, Commit: rootRef}) {
		t.Fatalf("root Append = %+v, %v", got, err)
	}
	input[0] ^= 0xff
	if got, err := b.Append(ctx, id, rootRef, history.ByteCommit{Ref: secondRef, Bytes: []byte{4, 5, 6}}); err != nil || got != (history.Observation{Head: secondRef, Commit: secondRef}) {
		t.Fatalf("second Append = %+v, %v", got, err)
	}
	if got, err := b.Append(ctx, otherID, history.CommitRef{}, history.ByteCommit{Ref: otherRef, Bytes: []byte{9}}); err != nil || got != (history.Observation{Head: otherRef, Commit: otherRef}) {
		t.Fatalf("other Append = %+v, %v", got, err)
	}
	if got, err := b.Append(ctx, id, history.CommitRef{}, history.ByteCommit{Ref: otherRef, Bytes: []byte{8}}); err != nil || got != (history.Observation{Head: secondRef, Commit: rootRef}) {
		t.Fatalf("CAS miss = %+v, %v", got, err)
	}

	req := history.ByteReadRequest{ReadRequest: history.ReadRequest{Through: secondRef, MaxCommits: 2}, MaxBytes: 7, MaxCommitBytes: 4}
	for _, mutate := range []func(*history.ByteReadRequest){
		func(r *history.ByteReadRequest) { r.MaxBytes = 0 },
		func(r *history.ByteReadRequest) { r.MaxCommits = 0 },
		func(r *history.ByteReadRequest) { r.MaxCommitBytes = 0 },
		func(r *history.ByteReadRequest) { r.Through = history.CommitRef{} },
		func(r *history.ByteReadRequest) { r.After, r.Through = secondRef, rootRef },
		func(r *history.ByteReadRequest) { r.Through = otherRef },
	} {
		bad := req
		mutate(&bad)
		if got, err := b.Read(ctx, id, bad); !errors.Is(err, history.ErrInvalid) || got != nil {
			t.Fatalf("invalid Read = %+v, %v", got, err)
		}
	}
	page, err := b.Read(ctx, id, req)
	if err != nil || len(page) != 2 || page[0].Ref != rootRef || !bytes.Equal(page[0].Bytes, original) || page[1].Ref != secondRef || !bytes.Equal(page[1].Bytes, []byte{4, 5, 6}) {
		t.Fatalf("Read = %+v, %v", page, err)
	}
	page[0].Bytes[0] ^= 0xff
	page, err = b.Read(ctx, id, req)
	if err != nil || len(page) != 2 || !bytes.Equal(page[0].Bytes, original) {
		t.Fatalf("Read alias = %+v, %v", page, err)
	}
	tooSmall := req
	tooSmall.MaxBytes = 3
	var hint history.PageTooSmallError
	if got, err := b.Read(ctx, id, tooSmall); !errors.As(err, &hint) || hint.RequiredBytes != 4 || got != nil {
		t.Fatalf("too-small Read = %+v, %v", got, err)
	}
	overCap := req
	overCap.MaxCommitBytes = 3
	if got, err := b.Read(ctx, id, overCap); !errors.Is(err, history.ErrInvalid) || got != nil {
		t.Fatalf("per-commit cap Read = %+v, %v", got, err)
	}

	// Concurrent root appends elect a single winner.
	raceID := resourceid.New("FOO")
	r1 := history.CommitRef{Sequence: 1, CID: contentid.Sum([]byte("race-1"))}
	r2 := history.CommitRef{Sequence: 1, CID: contentid.Sum([]byte("race-2"))}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			<-start
			ref := r1
			if i%2 == 1 {
				ref = r2
			}
			got, err := b.Append(ctx, raceID, history.CommitRef{}, history.ByteCommit{Ref: ref, Bytes: []byte{byte(i + 1)}})
			if err != nil || (got.Head != r1 && got.Head != r2) {
				t.Errorf("concurrent Append = %+v, %v", got, err)
			}
		})
	}
	close(start)
	wg.Wait()
	if got, err := b.Observe(ctx, raceID, 1); err != nil || (got.Head != r1 && got.Head != r2) || got.Commit != got.Head {
		t.Fatalf("post-race Observe = %+v, %v", got, err)
	}

	// Canceled operations fail without mutating state.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := b.Observe(canceled, id, 1); !errors.Is(err, context.Canceled) || got != (history.Observation{}) {
		t.Fatalf("canceled Observe = %+v, %v", got, err)
	}
	if got, err := b.Append(canceled, id, secondRef, history.ByteCommit{Ref: history.CommitRef{Sequence: 3, CID: rootRef.CID}, Bytes: []byte{7}}); !errors.Is(err, context.Canceled) || got != (history.Observation{}) {
		t.Fatalf("canceled Append = %+v, %v", got, err)
	}
	if got, err := b.Read(canceled, id, req); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("canceled Read = %+v, %v", got, err)
	}
	if got, err := b.Observe(ctx, id, 0); err != nil || got != (history.Observation{Head: secondRef}) {
		t.Fatalf("head after cancel = %+v, %v", got, err)
	}
}
