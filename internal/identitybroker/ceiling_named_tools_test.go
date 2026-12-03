package identitybroker_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/conformance"
)

// register registers an instance of def in f's session under parent, and
// reports the delegation from parent's run to the instance's run.
func (f ceilingFixture) register(t *testing.T, host, incarnation string, def identitybroker.DefinitionRef, parent identitybroker.AgentRef, parentHost, delegation, parentRun, run string) identitybroker.Registration {
	t.Helper()
	reg, err := f.b.RegisterAgent(context.Background(), testWorkload, identitybroker.RegisterAgentRequest{
		SessionID: f.s.ID, HostSessionID: host, Owner: testOwner, Incarnation: incarnation,
		Definition: def, Parent: parent, ParentHostSessionID: parentHost,
	})
	if err != nil {
		t.Fatalf("RegisterAgent %s: %v", def.Name, err)
	}
	if err := f.b.ReportDelegation(context.Background(), testWorkload, identitybroker.ReportDelegationRequest{
		SessionID: f.s.ID, Owner: testOwner, DelegationID: delegation,
		DelegatingRun: parentRun, DelegatingAgent: parent, ReceivingRun: run, ReceivingAgent: reg.Agent,
	}); err != nil {
		t.Fatalf("ReportDelegation(%s): %v", delegation, err)
	}
	return reg
}

// TestAuthorizeCallAllowsOnlyTheNamedTools pins check 7 for a definition
// that names the github tools it may call: the agent calls each named tool,
// calls no tool of calendar, which it references but names no tool of,
// and every other github tool, such as one the server adds or one it renames
// after the definition was loaded, is refused before any exchange, with the
// decision record naming the list. The server's sign-in tool stays allowed.
// A deployer started by that agent, whose
// own definition allows every github tool, and a built-in explorer under
// the deployer get the same list.
func TestAuthorizeCallAllowsOnlyTheNamedTools(t *testing.T) {
	f := newCeilingFixture(t)
	listed := f.register(t, "hostS-listed", "inc_hbcdefghijklmnopqrstuvwxya", conformance.ListedDefinition, f.main, f.s.HostSessionID, "D60", "R42", "R60")
	deployer := f.register(t, "hostS-listed-deployer", "inc_ibcdefghijklmnopqrstuvwxya", conformance.DeployerDefinition, listed.Agent, "hostS-listed", "D61", "R60", "R61")
	explorer := f.register(t, "hostS-listed-explorer", "inc_jbcdefghijklmnopqrstuvwxya", conformance.ExplorerDefinition, deployer.Agent, "hostS-listed-deployer", "D62", "R61", "R62")
	list := "github only " + strings.Join(conformance.ListedTools(), ",") + "," + identitybroker.GatewaySignInTool

	// The named tools and the server's sign-in tool, its route to connect.
	for _, tool := range append(conformance.ListedTools(), identitybroker.GatewaySignInTool) {
		f.wantAllowed(t, f.call(listed.Credential, "R60", "D60", "op-listed-"+tool, tool), list)
	}
	f.wantAllowed(t, f.list(listed.Credential, "R60", "D60", "op-listed-list"), list)
	// calendar is referenced too, but the tools list names none of its
	// tools, so none is allowed and nothing is exchanged for one.
	f.wantCeilingDenied(t, f.calendarCall(listed.Credential, "R60", "D60", "op-listed-calendar"), list)
	for _, tool := range []string{
		"pull_request_create",       // a tool the server adds after the definition was loaded
		"pull_request_get",          // pull_request_read, renamed by the server
		"pull_request_read.dry_run", // a named tool is an exact name, not a prefix
	} {
		f.wantCeilingDenied(t, f.call(listed.Credential, "R60", "D60", "op-listed-"+tool, tool), list)
	}

	f.wantAllowed(t, f.call(deployer.Credential, "R61", "D61", "op-listed-deployer-read", "pull_request_read"), list)
	f.wantAllowed(t, f.call(deployer.Credential, "R61", "D61", "op-listed-deployer-sign-in", identitybroker.GatewaySignInTool), list)
	f.wantCeilingDenied(t, f.call(deployer.Credential, "R61", "D61", "op-listed-deployer-create", "pull_request_create"), list)
	f.wantCeilingDenied(t, f.call(explorer.Credential, "R62", "D62", "op-listed-explorer-create", "pull_request_create"), list)
}

// TestAuthorizeCallIntersectsANamedListWithExclusions pins narrowing across
// the two forms. An agent with a list, started by the code reviewer, loses
// the listed tool the reviewer excludes; a reviewer started by an agent
// with a list gets that list, minus its own exclusion, whatever its own
// definition allows.
func TestAuthorizeCallIntersectsANamedListWithExclusions(t *testing.T) {
	f := newCeilingFixture(t)
	const narrowed = "github only pull_request_read,sign_in"

	listed := f.register(t, "hostS-reviewer-listed", "inc_kbcdefghijklmnopqrstuvwxya", conformance.ListedDefinition, f.reviewer, "hostS-reviewer", "D63", "R43", "R63")
	f.wantAllowed(t, f.call(listed.Credential, "R63", "D63", "op-reviewer-listed-read", "pull_request_read"), narrowed)
	f.wantCeilingDenied(t, f.call(listed.Credential, "R63", "D63", "op-reviewer-listed-merge", conformance.ReviewerExcludedTool), narrowed)

	parent := f.register(t, "hostS-listed-parent", "inc_lbcdefghijklmnopqrstuvwxya", conformance.ListedDefinition, f.main, f.s.HostSessionID, "D64", "R42", "R64")
	reviewer := f.register(t, "hostS-listed-reviewer", "inc_mbcdefghijklmnopqrstuvwxya", conformance.ReviewerDefinition, parent.Agent, "hostS-listed-parent", "D65", "R64", "R65")
	f.wantAllowed(t, f.call(reviewer.Credential, "R65", "D65", "op-listed-reviewer-read", "pull_request_read"), narrowed)
	f.wantCeilingDenied(t, f.call(reviewer.Credential, "R65", "D65", "op-listed-reviewer-list", "pull_request_list"), narrowed)
	f.wantCeilingDenied(t, f.call(reviewer.Credential, "R65", "D65", "op-listed-reviewer-merge", conformance.ReviewerExcludedTool), narrowed)
}

// calendarCall is a calendar call by the agent with cred, in run under
// delegation, as operation.
func (f ceilingFixture) calendarCall(cred identitybroker.Token, run, delegation, operation string) identitybroker.AuthorizeCallRequest {
	req := f.call(cred, run, delegation, operation, "")
	req.Server, req.Tool = "calendar", "calendar.lookup"
	return req
}
