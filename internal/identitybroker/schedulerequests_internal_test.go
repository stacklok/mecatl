package identitybroker

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// scheduleRequestOwner is the owner the schedule request cases name.
var scheduleRequestOwner = Owner{Issuer: "https://login.example.com", Subject: "alice-204"}

// TestScheduleDigestBounds: a run's open and a setup accept a digest whose
// version and value are each at most maxScheduleDigestBytes, and refuse one a
// byte longer.
func TestScheduleDigestBounds(t *testing.T) {
	atLimit, over := strings.Repeat("a", maxScheduleDigestBytes), strings.Repeat("a", maxScheduleDigestBytes+1)
	for name, tc := range map[string]struct {
		digest ScheduleDigest
		ok     bool
	}{
		"version and value at the limit": {ScheduleDigest{Version: atLimit, Value: atLimit}, true},
		"a version over the limit":       {ScheduleDigest{Version: over, Value: "sha256-0f1e2d3c"}, false},
		"a value over the limit":         {ScheduleDigest{Version: "1", Value: over}, false},
	} {
		run := OpenSessionRequest{
			HostSessionID: "hostRun57", Incarnation: "inc_cbcdefghijklmnopqrstuvwxya", Owner: scheduleRequestOwner,
			ScheduleID: "sch-nightly-7", Digest: tc.digest,
		}
		setup := BeginScheduleSetupRequest{
			ScheduleID: "sch-nightly-7", Owner: scheduleRequestOwner, AccessToken: NewToken("token"), Horizon: time.Now().Add(time.Hour),
			Definition: DefinitionRef{Source: SourceSystem, Name: BuiltinMain, Revision: "v1"}, Digest: tc.digest,
		}
		for request, err := range map[string]error{"a run's open": run.Validate(), "a setup": setup.Validate()} {
			if tc.ok && err != nil {
				t.Errorf("%s with %s: Validate = %v, want nil", request, name, err)
			}
			if !tc.ok && !isInvalid(err) {
				t.Errorf("%s with %s: Validate = %v, want CodeInvalidArgument", request, name, err)
			}
		}
	}
}

// TestListedToolsBounds: completing a setup accepts listed tools at each
// bound and refuses them a server, tool, or byte over it.
func TestListedToolsBounds(t *testing.T) {
	servers := func(n int) map[string][]string {
		listed := map[string][]string{}
		for i := range n {
			listed[fmt.Sprintf("server%d", i)] = []string{"list_issues"}
		}
		return listed
	}
	tools := func(n int) map[string][]string {
		listed := make([]string, n)
		for i := range listed {
			listed[i] = fmt.Sprintf("tool%d", i)
		}
		return map[string][]string{"github": listed}
	}
	named := func(n int) map[string][]string {
		return map[string][]string{"github": {"list_issues", strings.Repeat("t", n)}}
	}
	for name, tc := range map[string]struct {
		listed map[string][]string
		ok     bool
	}{
		"the most servers":           {servers(MaxListedServers), true},
		"a server too many":          {servers(MaxListedServers + 1), false},
		"the most tools on a server": {tools(MaxListedToolsPerServer), true},
		"a tool too many":            {tools(MaxListedToolsPerServer + 1), false},
		"the longest tool name":      {named(MaxListedToolNameBytes), true},
		"a tool name a byte longer":  {named(MaxListedToolNameBytes + 1), false},
	} {
		err := CompleteScheduleSetupRequest{ScheduleID: "sch-nightly-7", SetupID: "su_1", Owner: scheduleRequestOwner, ListedTools: tc.listed}.Validate()
		if tc.ok && err != nil {
			t.Errorf("%s: Validate = %v, want nil", name, err)
		}
		if !tc.ok && !isInvalid(err) {
			t.Errorf("%s: Validate = %v, want CodeInvalidArgument", name, err)
		}
	}
}

func isInvalid(err error) bool {
	return errors.Is(err, &Error{Code: CodeInvalidArgument})
}
