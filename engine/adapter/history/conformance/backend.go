package conformance

import (
	"bytes"
	"context"
	"errors"
	"math"
	"testing"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/history"
)

// backendContract checks the byte seam independently of History's protocol and
// codecs. References come from valid DTO fixtures; byte fixtures are complete
// DRISL items with opaque schemas.
func backendContract(t *testing.T, space backendSpace) {
	ctx := context.Background()
	id := resourceid.New("FOO")
	b := space.bind(id)
	_, root := encoded(t, id, history.CommitRef{}, "root")
	_, second := encoded(t, id, root, "second")
	_, competing := encoded(t, id, history.CommitRef{}, "competing")
	// These complete DRISL byte strings deliberately do not use the history commit
	// schema. Their contents are arbitrary, including 0xff.
	input := []byte{0x43, 0xff, 1, 2}
	original := bytes.Clone(input)
	secondBytes := []byte{0x42, 4, 5}
	got, err := b.Observe(ctx, id, 1)
	if err != nil || got != (history.Observation{}) {
		t.Fatalf("absent observation = %+v, %v", got, err)
	}
	accepted, err := b.Append(ctx, id, history.CommitRef{}, history.ByteCommit{Ref: root, Bytes: input})
	if err != nil || accepted != (history.Observation{Head: root, Commit: root}) {
		t.Fatalf("opaque append = %+v, %v", accepted, err)
	}
	input[0] ^= 0xff
	accepted, err = b.Append(ctx, id, root, history.ByteCommit{Ref: second, Bytes: secondBytes})
	if err != nil || accepted != (history.Observation{Head: second, Commit: second}) {
		t.Fatalf("successor CAS = %+v, %v", accepted, err)
	}
	for _, test := range []struct {
		ordinal int64
		ref     history.CommitRef
	}{{0, history.CommitRef{}}, {1, root}, {2, second}, {3, history.CommitRef{}}, {math.MaxInt64, history.CommitRef{}}} {
		got, err := b.Observe(ctx, id, test.ordinal)
		if err != nil || got != (history.Observation{Head: second, Commit: test.ref}) {
			t.Fatalf("ordinal %d = %+v, %v", test.ordinal, got, err)
		}
	}
	for _, r := range []history.CommitRef{root, competing} {
		got, err := b.Append(ctx, id, history.CommitRef{}, history.ByteCommit{Ref: r, Bytes: []byte{0x41, 8}})
		if err != nil || got != (history.Observation{Head: second, Commit: root}) {
			t.Fatalf("failed root CAS evidence = %+v, %v", got, err)
		}
	}
	if got, err := b.Append(ctx, id, root, history.ByteCommit{Ref: ref(2, "stale"), Bytes: []byte{0x41, 8}}); err != nil || got != (history.Observation{Head: second, Commit: second}) {
		t.Fatalf("failed successor CAS evidence = %+v, %v", got, err)
	}
	space.checkMembership(t, id)

	r := history.ByteReadRequest{ReadRequest: history.ReadRequest{Through: second, MaxCommits: 2}, MaxBytes: 7, MaxCommitBytes: 4}
	for _, mutate := range []func(*history.ByteReadRequest){
		func(r *history.ByteReadRequest) { r.MaxBytes = 0 },
		func(r *history.ByteReadRequest) { r.MaxBytes = -1 },
		func(r *history.ByteReadRequest) { r.MaxCommitBytes = 0 },
		func(r *history.ByteReadRequest) { r.MaxCommitBytes = -1 },
		func(r *history.ByteReadRequest) { r.MaxCommits = 0 },
		func(r *history.ByteReadRequest) { r.MaxCommits = -1 },
	} {
		invalid := r
		mutate(&invalid)
		page, err := b.Read(ctx, id, invalid)
		if !errors.Is(err, history.ErrInvalid) || page != nil {
			t.Fatalf("invalid byte budget = %+v, %v", page, err)
		}
	}
	page, err := b.Read(ctx, id, r)
	if err != nil || len(page) != 2 || page[0].Ref != root || page[1].Ref != second ||
		!bytes.Equal(page[0].Bytes, original) || !bytes.Equal(page[1].Bytes, secondBytes) {
		t.Fatalf("byte read = %+v, %v", page, err)
	}
	page[0].Bytes[0] ^= 0xff
	page[0] = history.ByteCommit{}
	page, err = b.Read(ctx, id, r)
	if err != nil || len(page) != 2 || !bytes.Equal(page[0].Bytes, original) {
		t.Fatalf("read alias = %+v, %v", page, err)
	}
	r.MaxCommits = 1
	page, err = b.Read(ctx, id, r)
	if err != nil || len(page) != 1 || page[0].Ref != root {
		t.Fatalf("count cap = %+v, %v", page, err)
	}
	r.MaxCommits, r.MaxBytes = 2, 6
	page, err = b.Read(ctx, id, r)
	if err != nil || len(page) != 1 || page[0].Ref != root {
		t.Fatalf("total byte cap = %+v, %v", page, err)
	}
	r.MaxBytes = 3
	page, err = b.Read(ctx, id, r)
	var hint history.PageTooSmallError
	if !errors.As(err, &hint) || hint.RequiredBytes != 4 || page != nil {
		t.Fatalf("first commit budget = %+v, %v", page, err)
	}
	r.MaxBytes, r.MaxCommitBytes = 7, 3
	page, err = b.Read(ctx, id, r)
	if !errors.Is(err, history.ErrInvalid) || page != nil {
		t.Fatalf("per-commit cap = %+v, %v", page, err)
	}
	r.MaxCommitBytes, r.After = 4, root
	page, err = b.Read(ctx, id, r)
	if err != nil || len(page) != 1 || page[0].Ref != second {
		t.Fatalf("before evidence = %+v, %v", page, err)
	}
	r.After = second
	page, err = b.Read(ctx, id, r)
	if err != nil || len(page) != 0 {
		t.Fatalf("byte EOF = %+v, %v", page, err)
	}
	r.Through, r.After = competing, history.CommitRef{}
	page, err = b.Read(ctx, id, r)
	if !errors.Is(err, history.ErrInvalid) || page != nil {
		t.Fatalf("foreign endpoint = %+v, %v", page, err)
	}
	canceled := canceledContext()
	if got, err := b.Observe(canceled, id, 1); !errors.Is(err, context.Canceled) || got != (history.Observation{}) {
		t.Fatalf("canceled Observe = %+v, %v", got, err)
	}
	if got, err := b.Append(canceled, id, second, history.ByteCommit{Ref: ref(3, "third"), Bytes: original}); !errors.Is(err, context.Canceled) || got != (history.Observation{}) {
		t.Fatalf("canceled Append = %+v, %v", got, err)
	}
	wantHead(t, b, id, second)
	r.Through = second
	if got, err := b.Read(canceled, id, r); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("canceled Read = %+v, %v", got, err)
	}
}

// backendAppendSequences checks index validation without History or commit codecs.
// Even a speculative expected head at MaxInt64 must fail before a CAS verdict.
func backendAppendSequences(t *testing.T, spaces spaceFactory) {
	cid, err := contentid.Parse("bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name                     string
		seed, expected, proposal int64
	}{
		{"non-1-root", 0, 0, 2},
		{"skipped-successor", 1, 1, 3},
		{"repeated-successor", 1, 1, 1},
		{"overflow-expected", 1, math.MaxInt64, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			id := resourceid.New("FOO")
			b := spaces(t).bind(id)
			at := func(sequence int64) history.CommitRef {
				if sequence == 0 {
					return history.CommitRef{}
				}
				return history.CommitRef{Sequence: sequence, CID: cid}
			}
			// These complete DRISL byte strings are not history commit schemas; the
			// valid CIDs exercise only indexed metadata at this storage boundary.
			opaque := []byte{0x41, 0xff}
			if test.seed != 0 {
				got, err := b.Append(ctx, id, history.CommitRef{}, history.ByteCommit{Ref: at(1), Bytes: opaque})
				if err != nil || got != (history.Observation{Head: at(1), Commit: at(1)}) {
					t.Fatalf("seed = %+v, %v", got, err)
				}
			}
			got, err := b.Append(ctx, id, at(test.expected), history.ByteCommit{Ref: at(test.proposal), Bytes: opaque})
			if !errors.Is(err, history.ErrInvalid) || got != (history.Observation{}) {
				t.Fatalf("invalid sequence = %+v, %v; want zero and ErrInvalid", got, err)
			}
			checkOrdinals := func(head int64) {
				t.Helper()
				for _, sequence := range []int64{0, 1, 2, 3, math.MaxInt64} {
					var occupied history.CommitRef
					if sequence > 0 && sequence <= head {
						occupied = at(sequence)
					}
					got, err := b.Observe(ctx, id, sequence)
					if err != nil || got != (history.Observation{Head: at(head), Commit: occupied}) {
						t.Fatalf("head %d ordinal %d = %+v, %v", head, sequence, got, err)
					}
				}
			}
			checkOrdinals(test.seed)
			next := at(test.seed + 1)
			got, err = b.Append(ctx, id, at(test.seed), history.ByteCommit{Ref: next, Bytes: opaque})
			if err != nil || got != (history.Observation{Head: next, Commit: next}) {
				t.Fatalf("valid append after rejection = %+v, %v", got, err)
			}
			checkOrdinals(next.Sequence)
		})
	}
	t.Run("invalid-refs", func(t *testing.T) {
		ctx := context.Background()
		id := resourceid.New("FOO")
		b := spaces(t).bind(id)
		root := ref(1, id.String())
		appendOK(t, b, id, history.CommitRef{}, history.ByteCommit{Ref: root, Bytes: []byte{0x41, 1}})
		for _, test := range []struct {
			name     string
			expected history.CommitRef
			commit   history.ByteCommit
		}{
			{"zero-CID expected", history.CommitRef{Sequence: 1}, history.ByteCommit{Ref: ref(2, "x"), Bytes: []byte{0x41, 1}}},
			{"negative expected", history.CommitRef{Sequence: -1, CID: root.CID}, history.ByteCommit{Ref: history.CommitRef{CID: root.CID}, Bytes: []byte{0x41, 1}}},
			{"zero-CID commit", root, history.ByteCommit{Ref: history.CommitRef{Sequence: 2}, Bytes: []byte{0x41, 1}}},
			{"empty bytes", root, history.ByteCommit{Ref: ref(2, "x"), Bytes: []byte{}}},
		} {
			if got, err := b.Append(ctx, id, test.expected, test.commit); !errors.Is(err, history.ErrInvalid) || got != (history.Observation{}) {
				t.Fatalf("%s = %+v, %v", test.name, got, err)
			}
		}
		wantHead(t, b, id, root)
	})
}

// boundedByteReadAllocation proves byte/count caps apply before copying retained
// data, including an excluded tail after a successful owned prefix.
// This intentionally is not part of the portable backend contract test.
func boundedByteReadAllocation(t *testing.T, space backendSpace) {
	id := resourceid.New("FOO")
	b := space.bind(id)
	_, root := encoded(t, id, history.CommitRef{}, "large opaque bytes")
	// 0x5a is a canonical 32-bit byte-string header for the 512 KiB body.
	stored := append([]byte{0x5a, 0, 8, 0, 0}, bytes.Repeat([]byte{1}, largeInputBytes)...)
	if got, err := b.Append(context.Background(), id, history.CommitRef{}, history.ByteCommit{Ref: root, Bytes: stored}); err != nil || got != (history.Observation{Head: root, Commit: root}) {
		t.Fatalf("store opaque bytes = %+v, %v", got, err)
	}
	for _, test := range []struct {
		name               string
		pageCap, commitCap int
	}{
		{"page-cap", 1, len(stored)},
		{"commit-cap", len(stored), 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := history.ByteReadRequest{ReadRequest: history.ReadRequest{Through: root, MaxCommits: 1}, MaxBytes: test.pageCap, MaxCommitBytes: test.commitCap}
			allocated := totalAlloc(t, func() {
				for range rejectedAppendCalls {
					got, err := b.Read(context.Background(), id, r)
					if err == nil || got != nil {
						t.Fatalf("bounded read = %+v, %v", got, err)
					}
				}
			})
			if allocated > rejectedAppendCalls*rejectedAppendAllocationLimit {
				t.Fatalf("bounded read allocated %d bytes", allocated)
			}
		})
	}

	prefixID := resourceid.New("FOO")
	prefixB := space.bind(prefixID)
	_, small := encoded(t, prefixID, history.CommitRef{}, "small opaque bytes")
	_, large := encoded(t, prefixID, small, "large opaque tail")
	prefix := []byte{0x43, 0xff, 2, 3}
	var expected history.CommitRef
	for _, commit := range []history.ByteCommit{{Ref: small, Bytes: prefix}, {Ref: large, Bytes: stored}} {
		if got, err := prefixB.Append(context.Background(), prefixID, expected, commit); err != nil || got != (history.Observation{Head: commit.Ref, Commit: commit.Ref}) {
			t.Fatalf("store prefix fixture = %+v, %v", got, err)
		}
		expected = commit.Ref
	}
	for _, test := range []struct {
		name                 string
		maxBytes, maxCommits int
	}{
		{"prefix-count-cap", len(prefix) + len(stored), 1},
		// The tail fits both per-commit and total caps, but not remaining bytes.
		{"prefix-remaining-byte-cap", len(stored), 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := history.ByteReadRequest{ReadRequest: history.ReadRequest{Through: large, MaxCommits: test.maxCommits}, MaxBytes: test.maxBytes, MaxCommitBytes: len(stored)}
			allocated := totalAlloc(t, func() {
				for range rejectedAppendCalls {
					got, err := prefixB.Read(context.Background(), prefixID, r)
					if err != nil || len(got) != 1 || got[0].Ref != small || !bytes.Equal(got[0].Bytes, prefix) {
						t.Fatalf("bounded prefix = %+v, %v", got, err)
					}
					// The next read must not see mutations to either returned slice.
					got[0].Bytes[0] ^= 0xff
					got[0] = history.ByteCommit{}
				}
			})
			if allocated > rejectedAppendCalls*rejectedAppendAllocationLimit {
				t.Fatalf("bounded prefix read allocated %d bytes; want at most %d", allocated, rejectedAppendCalls*rejectedAppendAllocationLimit)
			}
		})
	}
}
