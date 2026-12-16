package serverintegration

import (
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/internal/adapter/server/servertest"
)

// The fixtures of the servertest package, under the short names the moved
// tests use, as the server's own helpers_servertest_test.go names them.
var (
	newPlacementTestService = servertest.NewPlacementTestService
	dialGRPCSecure          = servertest.DialGRPCSecure
	bearerCtx               = servertest.BearerCtx
)

// allowRules returns a policy rule set that allows every tool call: the
// canonical allow-all floor. A copy of the server tests' helper.
func allowRules() []governance.Rule {
	return permpolicy.AllowAllFloorRules()
}
