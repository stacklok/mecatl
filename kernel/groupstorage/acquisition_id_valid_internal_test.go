package groupstorage

import (
	"strings"
	"testing"

	resourceid "github.com/stacklok/mecatl/kernel/id"
)

func TestAcquisitionIDValid(t *testing.T) {
	v := NewAcquisitionID()
	if !v.Valid() {
		t.Fatal("generated AcquisitionID must be valid")
	}
	if (AcquisitionID{}).Valid() {
		t.Fatal("zero AcquisitionID must not be valid")
	}
	wrongKind, err := resourceid.Parse("GEN" + strings.Repeat("1", 22))
	if err != nil {
		t.Fatal(err)
	}
	if (AcquisitionID{value: wrongKind}).Valid() {
		t.Fatal("wrong-kind AcquisitionID must not be valid")
	}
	if allocs := testing.AllocsPerRun(100, func() { _ = v.Valid() }); allocs != 0 {
		t.Errorf("Valid() allocs = %v, want 0", allocs)
	}
}
