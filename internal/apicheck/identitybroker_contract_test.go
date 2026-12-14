package apicheck

import (
	"bytes"
	"slices"
	"strings"
	"testing"
)

// The session server (internal/adapter/server) and internal/agentcredential
// depend on the identity broker's contract package, identitybroker/contract,
// and not on the broker's root package, so a module that holds the server does
// not hold the broker, its JWT-SVID signing and its audit records (#3192,
// #3093). These tests keep it that way. They run the query a reader can run by
// hand from the root of a checkout:
//
//	go list -deps -f '{{.ImportPath}}' ./internal/adapter/server ./internal/agentcredential

const (
	identityBrokerRoot     = "github.com/stacklok/mecatl/identitybroker"
	identityBrokerContract = identityBrokerRoot + "/contract"
	jwtModule              = "github.com/golang-jwt/jwt/v5"
)

// closureImportPaths returns the import paths in the non-test closure of
// pattern, run from dir, and the module path of each non-standard-library one.
func closureImportPaths(t *testing.T, dir, pattern string) (paths []string, modules map[string]string) {
	t.Helper()
	repo := repoRoot(t)
	cmd := checkoutGoCommand(repo, dir, "list", "-deps",
		"-f", "{{if not .Standard}}{{.ImportPath}} {{.Module.Path}} {{.Dir}}{{end}}", pattern)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps %s: %v\n%s", pattern, err, stderr.String())
	}
	modules = make(map[string]string)
	for line := range strings.SplitSeq(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		importPath, modulePath, sourceDir := fields[0], fields[1], fields[2]
		if modulePath == serverClosureRoot || strings.HasPrefix(modulePath, serverClosureRoot+"/") {
			readSources(t, sourceDir) // see readSources: keeps a cached PASS from outliving an edit
		}
		paths = append(paths, importPath)
		modules[importPath] = modulePath
	}
	return paths, modules
}

// TestServerAndAgentCredentialImportTheContractNotTheBroker is acceptance
// criterion 1 of #3192: the closure of each package lists the contract and
// not the broker's root package.
func TestServerAndAgentCredentialImportTheContractNotTheBroker(t *testing.T) {
	repo := repoRoot(t)
	for _, pattern := range []string{"./internal/agentcredential", "./internal/adapter/server"} {
		t.Run(pattern, func(t *testing.T) {
			paths, _ := closureImportPaths(t, repo, pattern)
			if !slices.Contains(paths, identityBrokerContract) {
				t.Errorf("go list -deps %s does not list %s", pattern, identityBrokerContract)
			}
			if slices.Contains(paths, identityBrokerRoot) {
				t.Errorf("go list -deps %s lists %s; import the contract package instead", pattern, identityBrokerRoot)
			}
		})
	}
}

// TestIdentityBrokerContractImportsOnlyJWT is acceptance criterion 2 of #3192:
// the closure of the contract has no package outside the standard library and
// golang-jwt/jwt/v5, so it lists no package of this repository but itself. The
// depguard rule internal-identitybroker-contract states the same for imports.
func TestIdentityBrokerContractImportsOnlyJWT(t *testing.T) {
	paths, modules := closureImportPaths(t, repoRoot(t)+"/identitybroker", "./contract")
	for _, importPath := range paths {
		if importPath == identityBrokerContract || modules[importPath] == jwtModule {
			continue
		}
		t.Errorf("the contract lists %s of module %s; it may list only itself, %s and the standard library", importPath, modules[importPath], jwtModule)
	}
	if !slices.Contains(paths, identityBrokerContract) || !slices.ContainsFunc(paths, func(p string) bool { return modules[p] == jwtModule }) {
		t.Errorf("the contract lists %v; want itself and %s", paths, jwtModule)
	}
}
