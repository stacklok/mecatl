package id

import (
	"strings"
	"testing"

	resourceid "github.com/stacklok/mecatl/engine/id"
)

func TestSessionIDValid(t *testing.T) {
	v := NewSessionID()
	if !v.Valid() {
		t.Fatal("generated SessionID must be valid")
	}
	if (SessionID{}).Valid() {
		t.Fatal("zero SessionID must not be valid")
	}
	wrongKind, err := resourceid.Parse("RUN" + strings.Repeat("1", 22))
	if err != nil {
		t.Fatal(err)
	}
	if (SessionID{value: wrongKind}).Valid() {
		t.Fatal("wrong-kind SessionID must not be valid")
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = v.Valid() }); allocs != 0 {
		t.Errorf("Valid() allocs = %v, want 0", allocs)
	}
}
