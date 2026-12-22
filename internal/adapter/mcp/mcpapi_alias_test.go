package mcp

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/stacklok/mecatl/serverkit/mcpapi"
)

// The adapter's DTOs and sentinel are aliases of the leaf package's, so the server
// (which names the leaf types) and the adapter (which returns them) share one type
// and one error value. An alias has the identical reflect.Type; a defined type with
// the same fields would not.
func TestMCPAPIAliasesAreExact(t *testing.T) {
	tests := []struct {
		name          string
		adapter, leaf reflect.Type
	}{
		{"Resource", reflect.TypeFor[Resource](), reflect.TypeFor[mcpapi.Resource]()},
		{"ResourceContents", reflect.TypeFor[ResourceContents](), reflect.TypeFor[mcpapi.ResourceContents]()},
		{"Prompt", reflect.TypeFor[Prompt](), reflect.TypeFor[mcpapi.Prompt]()},
		{"PromptArgument", reflect.TypeFor[PromptArgument](), reflect.TypeFor[mcpapi.PromptArgument]()},
		{"PromptResult", reflect.TypeFor[PromptResult](), reflect.TypeFor[mcpapi.PromptResult]()},
		{"PromptMessage", reflect.TypeFor[PromptMessage](), reflect.TypeFor[mcpapi.PromptMessage]()},
		{"ClientServer", reflect.TypeFor[ClientServer](), reflect.TypeFor[mcpapi.ClientServer]()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.adapter != tt.leaf {
				t.Fatalf("mcp.%s is %v, want the identical type %v", tt.name, tt.adapter, tt.leaf)
			}
		})
	}
}

// Values cross the boundary in both directions with no conversion.
func TestMCPAPIAliasValuesAssignBothWays(t *testing.T) {
	toLeaf := func(p Prompt) mcpapi.Prompt { return p }
	toAdapter := func(p mcpapi.Prompt) Prompt { return p }
	back := toAdapter(toLeaf(Prompt{Name: "p", Arguments: []PromptArgument{{Name: "a"}}}))
	if back.Name != "p" || back.Arguments[0].Name != "a" {
		t.Fatalf("prompt changed across the alias: %+v", back)
	}
}

func TestErrUnknownServerIsTheLeafSentinel(t *testing.T) {
	// Identity, not errors.Is: errors.Is would also pass if one wrapped the other,
	// which would break matching in the reverse direction.
	if ErrUnknownServer != mcpapi.ErrUnknownServer {
		t.Fatal("mcp.ErrUnknownServer and mcpapi.ErrUnknownServer must be one error value")
	}
	wrapped := fmt.Errorf("list: %w", ErrUnknownServer)
	if !errors.Is(wrapped, mcpapi.ErrUnknownServer) {
		t.Fatal("an adapter-wrapped ErrUnknownServer must match the leaf sentinel")
	}
}
