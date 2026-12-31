package id

import (
	"strings"
	"testing"

	resourceid "github.com/stacklok/mecatl/kernel/id"
)

func TestGroupIDValid(t *testing.T) {
	v := NewGroupID()
	if !v.Valid() {
		t.Fatal("generated GroupID must be valid")
	}
	if (GroupID{}).Valid() {
		t.Fatal("zero GroupID must not be valid")
	}
	wrongKind, err := resourceid.Parse("SES" + strings.Repeat("1", 22))
	if err != nil {
		t.Fatal(err)
	}
	if (GroupID{value: wrongKind}).Valid() {
		t.Fatal("wrong-kind GroupID must not be valid")
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = v.Valid() }); allocs != 0 {
		t.Errorf("Valid() allocs = %v, want 0", allocs)
	}
}
