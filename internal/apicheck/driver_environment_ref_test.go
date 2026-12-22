package apicheck

import (
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	driverv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/driver/v1"
)

// TestDriverStorageKeepsExactEnvironmentRef pins the trusted driver storage side
// of the placement boundary: a stored session keeps its exact private
// environment_ref (kind, id, revision). The public side, that no Harness field or
// HTTP projection exposes placement, is TestPathSurfaceInventoryEnforcesPublicBoundary
// in serverkit/server. The check lives here so the serverkit module does not require
// the driver contracts module for it.
func TestDriverStorageKeepsExactEnvironmentRef(t *testing.T) {
	driverFields := (&driverv1.SessionMetadataEntry{}).ProtoReflect().Descriptor().Fields()
	if driverFields.ByName("environment_ref") == nil {
		t.Fatal("trusted driver storage lost exact private environment_ref")
	}
	storedRef := (&driverv1.StoredEnvironmentRef{}).ProtoReflect().Descriptor().Fields()
	for _, name := range []protoreflect.Name{"kind", "id", "revision"} {
		if storedRef.ByName(name) == nil {
			t.Fatalf("trusted driver StoredEnvironmentRef missing %s", name)
		}
	}
}
