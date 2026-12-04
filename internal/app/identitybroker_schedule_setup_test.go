package app

import (
	"slices"
	"testing"

	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig/brokerconfigtest"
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
	ceiling := scheduleSetupCeiling(records)
	if len(ceiling) != 2 || ceiling[0].Server != "calendar" || ceiling[1].Server != "tasks" ||
		len(ceiling[0].OnlyTools)+len(ceiling[1].OnlyTools)+len(ceiling[0].ExceptTools)+len(ceiling[1].ExceptTools) != 0 {
		t.Fatalf("setup reports the ceiling %+v, want every tool of each gateway server", ceiling)
	}
	none, err := loadIdentityBrokerDefinitions(t.Context(), Config{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := scheduleSetupServers(none); len(got) != 0 || len(scheduleSetupCeiling(none)) != 0 {
		t.Fatalf("setup without a gateway lists %v, want none", got)
	}
}

// TestIdentityBrokerReportsWhetherScheduleGrantsCanBeIssued: the broker
// reports schedule grants as issuable only when it is built with an AS-1 that
// does not turn them off; the server offers schedule setup from that.
func TestIdentityBrokerReportsWhetherScheduleGrantsCanBeIssued(t *testing.T) {
	key := newBrokerClientKey(t)
	withGrants, withoutGrants := unusedAS1("https://as1.example"), unusedAS1("https://as1.example")
	withoutGrants.NoScheduleGrants = true
	for name, tc := range map[string]struct {
		as1  *IdentityBrokerAS1
		want bool
	}{
		"no AS-1":                      {nil, false},
		"AS-1 with schedule grants":    {withGrants, true},
		"AS-1 without schedule grants": {withoutGrants, false},
	} {
		t.Run(name, func(t *testing.T) {
			broker, err := newIdentityBroker(t.Context(), Config{IdentityBrokerAS1: tc.as1}, testBrokerFile(t, brokerconfigtest.Options{BrokerClientKey: key}), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(broker.closeAudit)
			if got := broker.parts().scheduleGrants; got != tc.want {
				t.Fatalf("scheduleGrants = %v, want %v", got, tc.want)
			}
		})
	}
}
