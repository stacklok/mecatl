package conformance

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
)

// sortedMembers commits n roots of kind in b and returns them in text order.
func sortedMembers(t *testing.T, b groupstorage.Backend, gen groupstorage.Generation, kind resourceid.Kind, n int) []resourceid.ID {
	t.Helper()
	ids := make([]resourceid.ID, n)
	for i := range ids {
		ids[i] = resourceid.New(kind)
		appendRoot(t, b, gen, ids[i])
	}
	slices.SortFunc(ids, func(a, b resourceid.ID) int { return strings.Compare(a.String(), b.String()) })
	return ids
}

// wantPage requires one exact page and returns it.
func wantPage(t *testing.T, b groupstorage.Backend, kind resourceid.Kind, req groupstorage.MemberPageRequest, next resourceid.ID, want ...resourceid.ID) groupstorage.MemberPage {
	t.Helper()
	page, err := b.Members(context.Background(), kind, req)
	if err != nil || !slices.Equal(page.Members, want) || page.Next != next {
		t.Fatalf("Members(%s, %+v) = %+v, %v; want %v next %v", kind, req, page, err, want, next)
	}
	for i := 1; i < len(page.Members); i++ {
		if page.Members[i-1].String() >= page.Members[i].String() {
			t.Fatalf("Members not in full ID text order: %v", page.Members)
		}
	}
	return page
}

func membersEmpty(t *testing.T, h Harness) {
	// Members needs no lease and works before the first Claim.
	b := open(t, h)
	wantPage(t, b, "SES", groupstorage.MemberPageRequest{Limit: 2}, resourceid.ID{})
	claim(t, h, b)
	wantPage(t, b, "SES", groupstorage.MemberPageRequest{Limit: 2}, resourceid.ID{})
	wantPage(t, b, "SES", groupstorage.MemberPageRequest{After: resourceid.New("SES"), Limit: 2}, resourceid.ID{})
}

func membersKindIsolation(t *testing.T, h Harness) {
	b, gen := claimed(t, h)
	other, otherGen := claimed(t, h)
	sessions := sortedMembers(t, b, gen, "SES", 2)
	environments := sortedMembers(t, b, gen, "ENV", 1)
	foreign := sortedMembers(t, other, otherGen, "SES", 1)
	wantPage(t, b, "SES", groupstorage.MemberPageRequest{Limit: 10}, resourceid.ID{}, sessions...)
	wantPage(t, b, "ENV", groupstorage.MemberPageRequest{Limit: 10}, resourceid.ID{}, environments...)
	wantPage(t, b, "FOO", groupstorage.MemberPageRequest{Limit: 10}, resourceid.ID{})
	wantPage(t, other, "SES", groupstorage.MemberPageRequest{Limit: 10}, resourceid.ID{}, foreign...)
	wantPage(t, other, "ENV", groupstorage.MemberPageRequest{Limit: 10}, resourceid.ID{})
	// Membership is permanent: it survives release and supersession.
	if err := b.Release(context.Background(), gen); err != nil {
		t.Fatal(err)
	}
	wantPage(t, b, "SES", groupstorage.MemberPageRequest{Limit: 10}, resourceid.ID{}, sessions...)
}

func membersPagination(t *testing.T, h Harness) {
	for _, test := range []struct {
		name  string
		count int
		pages [][2]int // member index ranges [from, to) per page
	}{
		{"partial last page", 5, [][2]int{{0, 2}, {2, 4}, {4, 5}}},
		{"exact multiple", 4, [][2]int{{0, 2}, {2, 4}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			b, gen := claimed(t, h)
			// Interleave other kinds sorting before and after "SES" so Limit and
			// Next must apply after kind filtering.
			sortedMembers(t, b, gen, "AAA", 3)
			sortedMembers(t, b, gen, "ZZZ", 3)
			ids := sortedMembers(t, b, gen, "SES", test.count)
			var after resourceid.ID
			for i, bounds := range test.pages {
				var next resourceid.ID
				if i < len(test.pages)-1 {
					next = ids[bounds[1]-1]
				}
				req := groupstorage.MemberPageRequest{After: after, Limit: 2}
				page := wantPage(t, b, "SES", req, next, ids[bounds[0]:bounds[1]]...)
				// The returned slice is owned by the caller.
				page.Members[0] = resourceid.ID{}
				wantPage(t, b, "SES", req, next, ids[bounds[0]:bounds[1]]...)
				after = next
			}
			// A cursor at the last member yields an empty terminal page.
			wantPage(t, b, "SES", groupstorage.MemberPageRequest{After: ids[test.count-1], Limit: 2}, resourceid.ID{})
		})
	}
}

func membersValidation(t *testing.T, h Harness) {
	b, gen := claimed(t, h)
	sortedMembers(t, b, gen, "SES", 1)
	for _, test := range []struct {
		name string
		kind resourceid.Kind
		req  groupstorage.MemberPageRequest
	}{
		{"zero limit", "SES", groupstorage.MemberPageRequest{}},
		{"negative limit", "SES", groupstorage.MemberPageRequest{Limit: -1}},
		{"lowercase kind", "ses", groupstorage.MemberPageRequest{Limit: 1}},
		{"short kind", "SE", groupstorage.MemberPageRequest{Limit: 1}},
		{"empty kind", "", groupstorage.MemberPageRequest{Limit: 1}},
		{"wrong cursor kind", "SES", groupstorage.MemberPageRequest{After: resourceid.New("ENV"), Limit: 1}},
	} {
		if page, err := b.Members(context.Background(), test.kind, test.req); !errors.Is(err, groupstorage.ErrInvalid) || page.Members != nil || page.Next != (resourceid.ID{}) {
			t.Fatalf("%s Members = %+v, %v", test.name, page, err)
		}
	}
	if page, err := b.Members(canceledContext(), "SES", groupstorage.MemberPageRequest{Limit: 1}); !errors.Is(err, context.Canceled) || page.Members != nil || page.Next != (resourceid.ID{}) {
		t.Fatalf("canceled Members = %+v, %v", page, err)
	}
}
