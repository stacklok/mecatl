package mcpbroker

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/stacklok/mecatl/internal/agentcredential"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// ListScheduleSetupTools is a schedule setup's listing (design "Schedule
// setup", "Connections"): it lists each of servers through the gateway, as
// workspace enrollment does, with a token the identity broker issues for
// each listing to the main agent of root, the setup's listing session, in
// run, the run mecak8s started for the setup. It returns the real tools each
// server listed, by their names on the server and without its sign-in tool.
//
// A server that lists no tools, or only its sign-in tool, or whose listing
// AS-2 refuses with subject_unknown or consent_required, is left out of the
// result: its provider is not connected while the owner is present, and the
// owner can connect it and set the schedule up again. Any other failure,
// including a gateway that routes none of servers, fails the listing.
//
// Shortcut: a server whose connection is missing is left out instead of being connected while the owner is present; removed by #2592.
func (r *Runtime) ListScheduleSetupTools(ctx context.Context, root string, run agentcredential.Run, servers []string) (map[string][]string, error) {
	if run.IsZero() {
		return nil, errors.New("mcpbroker: a schedule setup's listing needs its run")
	}
	listed := make(map[string][]string, len(servers))
	if len(servers) == 0 {
		return listed, nil
	}
	if r.gateway == nil {
		return nil, errors.New("mcpbroker: a schedule setup's listing needs a gateway")
	}
	listing := &gatewayListing{r: r, root: root, run: run}
	for _, server := range servers {
		if !r.gatewayRoutes(server) {
			return nil, fmt.Errorf("mcpbroker: the gateway does not route server %q", server)
		}
		tools, _, err := listing.list(ctx, server)
		if errors.Is(err, identitybroker.ReasonError(identitybroker.ReasonSubjectUnknown, "")) ||
			errors.Is(err, identitybroker.ReasonError(identitybroker.ReasonConsentRequired, "")) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var names []string
		for _, t := range tools {
			if !t.SignIn {
				names = append(names, t.Name)
			}
		}
		if len(names) == 0 {
			continue
		}
		slices.Sort(names)
		listed[server] = slices.Compact(names)
	}
	return listed, nil
}
