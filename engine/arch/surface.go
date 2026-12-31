// Package arch holds the whole-graph layering assertions for mecatl's clean
// core. This file carries the ONE non-test export of the package: CorePackages,
// the canonical list of the engine module's compatibility-committed core
// packages. Everything else in the package is _test.go layering proofs.
package arch

// modulePrefix is the mecatl module path prefix shared by CorePackages and the
// layering walk in layering_test.go.
const modulePrefix = "github.com/stacklok/mecatl/"

// CorePackages lists the engine module's compatibility-committed packages by
// full import path. The layering tests and public API snapshot gate must cover
// exactly this set. See engine/COMPATIBILITY.md for the compatibility policy.
var CorePackages = []string{
	modulePrefix + "engine/id",
	modulePrefix + "engine/kernel/codec",
	modulePrefix + "engine/kernel/views",
	modulePrefix + "engine/kernel/value",
	modulePrefix + "engine/kernel/contentid",
	modulePrefix + "engine/kernel/history",
	modulePrefix + "engine/kernel/history/format",
	modulePrefix + "engine/kernel/session/id",
	modulePrefix + "engine/kernel/modelrequest",
	modulePrefix + "engine/kernel/modelrequest/format",
	modulePrefix + "engine/kernel/session",
	modulePrefix + "engine/kernel/session/format",
	modulePrefix + "engine/kernel/resourcegroup/id",
	modulePrefix + "engine/kernel/groupstorage",
	modulePrefix + "engine/kernel/resourcegroup",
	modulePrefix + "engine/kernel/sessiongate",
	modulePrefix + "engine/kernel/modelexec",
	modulePrefix + "engine/kernel/modelresilience",
	modulePrefix + "engine/kernel/toolexec",
	modulePrefix + "engine/kernel/sessionruntime",
	modulePrefix + "engine/kernel/toolcatalog",
	modulePrefix + "engine/kernel/sessiondebug",
	modulePrefix + "engine/session",
	modulePrefix + "engine/governance",
	modulePrefix + "engine/learning",
	modulePrefix + "engine/tool",
	modulePrefix + "engine/prompt",
	modulePrefix + "engine/port",
	modulePrefix + "engine/team",
	modulePrefix + "engine/agent",
}
