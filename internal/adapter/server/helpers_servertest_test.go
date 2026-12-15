package server_test

import "github.com/stacklok/mecatl/internal/adapter/server/servertest"

// The fixtures of the servertest package, under the short names these tests use.
// They are not copies: the integration tests that leave this directory (#3195)
// call servertest directly.
var (
	newPlacementTestService = servertest.NewPlacementTestService
	dialGRPC                = servertest.DialGRPC
	dialGRPCSecure          = servertest.DialGRPCSecure
	bearerCtx               = servertest.BearerCtx
)

// testPlacementProvider binds every session to an in-memory workspace, "/ws" unless
// its Root says otherwise.
type testPlacementProvider = servertest.PlacementProvider
