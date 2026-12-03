package app

import (
	"slices"
	"testing"
)

// TestScheduleSetupListsTheBuiltinMainsServers: a schedule setup lists the
// gateway servers in the built-in main's ceiling, the definition schedules
// run, which grants every gateway server; with no gateway it lists none.
func TestScheduleSetupListsTheBuiltinMainsServers(t *testing.T) {
	records, err := loadIdentityBrokerDefinitions(t.Context(), Config{}, []string{"tasks", "calendar"})
	if err != nil {
		t.Fatal(err)
	}
	if got := scheduleSetupServers(records); !slices.Equal(got, []string{"calendar", "tasks"}) {
		t.Fatalf("setup lists %v, want every gateway server", got)
	}
	none, err := loadIdentityBrokerDefinitions(t.Context(), Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := scheduleSetupServers(none); len(got) != 0 {
		t.Fatalf("setup without a gateway lists %v, want none", got)
	}
}
