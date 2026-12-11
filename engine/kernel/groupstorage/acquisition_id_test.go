package groupstorage_test

import (
	"strings"
	"testing"

	resourceid "github.com/stacklok/mecatl/engine/id"
	"github.com/stacklok/mecatl/engine/kernel/groupstorage"
)

func TestAcquisitionID(t *testing.T) {
	value := groupstorage.NewAcquisitionID()
	parsed, err := groupstorage.ParseAcquisitionID(value.String())
	if err != nil || parsed != value || value.ResourceID().Kind() != "ACQ" {
		t.Fatalf("round trip: %v, %v", parsed, err)
	}
	if other := groupstorage.NewAcquisitionID(); other == value {
		t.Fatal("generated acquisition IDs must be distinct")
	}
	if !map[groupstorage.AcquisitionID]bool{value: true}[parsed] {
		t.Fatal("equal acquisition IDs must be interchangeable map keys")
	}
	var zero groupstorage.AcquisitionID
	if zero.String() != "" || zero.ResourceID() != (resourceid.ID{}) {
		t.Fatal("zero acquisition ID must remain unset")
	}
	for _, text := range []string{
		"",
		resourceid.New("GEN").String(),
		"GEN" + strings.Repeat("1", 22),
		"acq" + strings.TrimPrefix(value.String(), "ACQ"),
		value.String() + "1",
	} {
		got, err := groupstorage.ParseAcquisitionID(text)
		if err == nil || got != zero {
			t.Errorf("ParseAcquisitionID(%q) = %v, %v; want zero and error", text, got, err)
		}
	}
}
