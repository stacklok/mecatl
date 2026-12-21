package mcpbroker_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/mcpbroker"
)

// helperRouted stands for a gateway tool that offers a helper variant to
// subagents and team members, an interface the server asserts.
type helperRouted struct{ enrollmentTool }

func (*helperRouted) HelperGatewayTool() (tool.Tool, bool) { return nil, false }

// A scheduled run's catalogue keeps the attachment's own tools, so an
// interface the contract does not know, such as a gateway tool's helper
// variant, survives; its slices are copies.
func TestScheduledRunCatalogueKeepsTheToolsItWasGiven(t *testing.T) {
	routed := &helperRouted{enrollmentTool{spec: tool.ToolSpec{Name: "mcp__calendar__echo"}}}
	tools := []tool.Tool{routed}
	missing := []string{"calendar.agenda"}
	c, err := mcpbroker.NewScheduledRunCatalogue(tools, missing)
	if err != nil {
		t.Fatalf("NewScheduledRunCatalogue: %v", err)
	}
	got := c.Tools()
	if len(got) != 1 || got[0] != tool.Tool(routed) {
		t.Fatalf("Tools() = %v, want the tool given", got)
	}
	if _, ok := got[0].(interface{ HelperGatewayTool() (tool.Tool, bool) }); !ok {
		t.Fatal("the catalogue's tool lost its helper variant")
	}
	if !slices.Equal(c.ToolNames(), []string{"mcp__calendar__echo"}) || !slices.Equal(c.MissingTools(), missing) {
		t.Fatalf("names %v, missing %v", c.ToolNames(), c.MissingTools())
	}
	tools[0], missing[0] = nil, "changed"
	got[0] = nil
	if c.Tools()[0] != tool.Tool(routed) || c.MissingTools()[0] != "calendar.agenda" {
		t.Fatal("the catalogue shares a slice with its caller")
	}
	if routed.specCalls != 1 {
		t.Fatalf("the spec was read %d times, want once", routed.specCalls)
	}
}

func TestScheduledRunCatalogueRefusesAnInvalidToolSet(t *testing.T) {
	echo := func() tool.Tool { return &enrollmentTool{spec: tool.ToolSpec{Name: "mcp__calendar__echo"}} }
	for name, tools := range map[string][]tool.Tool{
		"a nil tool":      {nil},
		"a duplicate":     {echo(), echo()},
		"a plan-only one": {&enrollmentPlanOnlyTool{enrollmentTool{spec: tool.ToolSpec{Name: "plan"}}}},
	} {
		if _, err := mcpbroker.NewScheduledRunCatalogue(tools, nil); !errors.Is(err, mcpbroker.ErrInvalidScheduledRunCatalogue) {
			t.Errorf("%s: err = %v, want ErrInvalidScheduledRunCatalogue", name, err)
		}
	}
}
