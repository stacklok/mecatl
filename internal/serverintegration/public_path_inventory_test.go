package serverintegration

import (
	"reflect"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

// TestPublicPathInventoryRemainsClosed is the half of the server test of the
// same name (local_session_context_contract_test.go) that reads the mecatui
// client types, which live in the root module. The wire and HTTP halves stay in
// the server tests.
func TestPublicPathInventoryRemainsClosed(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeOf(client.Placement{}), reflect.TypeOf(client.SessionSnapshot{})} {
		for i := 0; i < typ.NumField(); i++ {
			name := strings.ToLower(typ.Field(i).Name)
			for _, fragment := range []string{"path", "workspace", "cwd", "root", "mount", "environmentref"} {
				if strings.Contains(name, fragment) {
					t.Fatalf("ordinary client type %s exposes placement field %s", typ, typ.Field(i).Name)
				}
			}
		}
	}
}

// TestPathSurfaceInventoryEnforcesPublicBoundary is the half of the server test
// of the same name (path_surface_inventory_test.go) that reads the mecatui
// client types, which live in the root module. The wire and HTTP halves stay in
// the server tests.
func TestPathSurfaceInventoryEnforcesPublicBoundary(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeOf(client.Placement{}), reflect.TypeOf(client.SessionSnapshot{})} {
		for i := 0; i < typ.NumField(); i++ {
			name := strings.ToLower(typ.Field(i).Name)
			for _, fragment := range []string{"path", "workspace", "cwd", "root", "mount", "environmentref"} {
				if strings.Contains(name, fragment) {
					t.Fatalf("public mecatui client type %s exposes field %s", typ, typ.Field(i).Name)
				}
			}
		}
	}
}
