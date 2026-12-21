package apicheck

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The serverkit module (serverkit/, github.com/stacklok/mecatl/serverkit) holds the
// session server and the packages that moved with it (#3093, #3196). The root
// module requires it, so it must never require the root module in return, and no
// package it builds, tests included, may belong to the root module: an outside host
// that imports the module does not have the root. These guards run with the checkout
// workspace, where an import of a root package builds even without a require line;
// `task test:serverkit-standalone` checks the same without the workspace once the
// sibling tags it pins are published.

const (
	serverkitModule         = serverClosureSession
	sessionMCPBroker        = serverkitModule + "/mcpbroker"
	sessionAgentCredential  = serverkitModule + "/agentcredential"
	sessionAffinityContract = contractsModule + "/sessionaffinity"
)

// rootRequirement reports whether mod requires the root module.
func rootRequirement(mod goModFile) bool {
	return slices.Contains(mecatlRequirements(mod), mecatlModulePrefix)
}

// rootPackages returns the packages of the root module in the output of
// `go list -deps -test -f '{{with .Module}}{{.Path}}{{end}} {{.ImportPath}}'`, one
// "module import-path" line per package. The " [pkg.test]" suffix go list gives a
// package rebuilt for a test binary is dropped, so a package counts once.
func rootPackages(output string) []string {
	var found []string
	for line := range strings.SplitSeq(output, "\n") {
		modulePath, importPath, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || modulePath != mecatlModulePrefix {
			continue
		}
		importPath, _, _ = strings.Cut(importPath, " [")
		if !slices.Contains(found, importPath) {
			found = append(found, importPath)
		}
	}
	return found
}

// TestServerkitModuleRequiresNoRootModule: a require line on the root module would
// close a cycle (the root requires the serverkit module), and workspace mode hides it.
func TestServerkitModuleRequiresNoRootModule(t *testing.T) {
	repo := repoRoot(t)
	mod := readGoMod(t, repo, filepath.Join(repo, "serverkit", "go.mod"))
	if mod.Module.Path != serverkitModule {
		t.Fatalf("serverkit/go.mod declares module %q, want %q", mod.Module.Path, serverkitModule)
	}
	if rootRequirement(mod) {
		t.Fatalf("serverkit/go.mod requires %s; the serverkit module must never require the root module", mecatlModulePrefix)
	}
}

// TestServerkitModuleReachesNoRootPackage is acceptance criterion 1 of #3196: the
// module's whole package closure, tests included, holds no root-module package.
func TestServerkitModuleReachesNoRootPackage(t *testing.T) {
	repo := repoRoot(t)
	dir := filepath.Join(repo, "serverkit")
	cmd := checkoutGoCommand(repo, dir, "list", "-deps", "-test",
		"-f", "{{with .Module}}{{.Path}}{{end}}\t{{.ImportPath}}\t{{.Dir}}", "./...")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps -test ./... in serverkit/: %v\n%s", err, stderr.String())
	}
	var pairs strings.Builder
	modules := 0
	for line := range strings.SplitSeq(string(output), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 3 || fields[0] == "" {
			continue
		}
		pairs.WriteString(fields[0] + " " + fields[1] + "\n")
		if fields[0] == serverkitModule {
			// Read the module's sources so a cached PASS does not outlive an edit
			// of its imports (see readSources).
			modules++
			readSources(t, fields[2])
		}
	}
	if modules == 0 {
		t.Fatalf("go list -deps -test ./... in serverkit/ listed no package of %s; the guard would pass vacuously", serverkitModule)
	}
	if _, err := os.ReadFile(filepath.Join(dir, "go.mod")); err != nil {
		t.Fatalf("read serverkit/go.mod: %v", err)
	}
	// A package directory added under serverkit/ and an edit of go.work change the
	// closure without touching a file read above; read both so a cached PASS does
	// not outlive them.
	if _, err := os.ReadDir(dir); err != nil {
		t.Fatalf("read the serverkit/ directory: %v", err)
	}
	readSources(t, repo)
	if found := rootPackages(pairs.String()); len(found) > 0 {
		t.Fatalf("the serverkit module, tests included, reaches root-module packages %v; the module must build without the root module (move the code into the module, or the test to internal/serverintegration)", found)
	}
}

// TestServerkitModuleGuardsRejectTheRoot is the negative control of the two tests
// above: a go.mod that requires the root module, in single-line or block form, and
// a closure that lists a root package, test variants included, are rejected; the
// sibling modules and third-party modules are not.
func TestServerkitModuleGuardsRejectTheRoot(t *testing.T) {
	repo := repoRoot(t)
	for _, tt := range []struct {
		name, body string
		want       bool
	}{
		{"root", "require " + mecatlModulePrefix + " v0.0.52\n", true},
		{"root in a block", "require (\n\t" + mecatlModulePrefix + " v0.0.0\n\tgoogle.golang.org/grpc v1.85.0\n)\n", true},
		{"siblings only", "require (\n\t" + serverClosureEngine + " v0.19.0\n\t" + contractsModule + " v0.1.0\n)\n", false},
		{"lookalike prefix", "require " + mecatlModulePrefix + "x v0.1.0\n", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "go.mod")
			if err := os.WriteFile(path, []byte("module "+serverkitModule+"\n\ngo 1.27\n\n"+tt.body), 0o600); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
			if got := rootRequirement(readGoMod(t, repo, path)); got != tt.want {
				t.Fatalf("rootRequirement = %v, want %v", got, tt.want)
			}
		})
	}
	output := serverkitModule + "/server " + serverkitModule + "/server\n" +
		serverClosureEngine + " " + serverClosureEngine + "/port\n" +
		mecatlModulePrefix + " " + mecatlModulePrefix + "/internal/adapter/microvm [" + serverkitModule + "/server.test]\n" +
		mecatlModulePrefix + " " + mecatlModulePrefix + "/internal/adapter/microvm\n" +
		mecatlModulePrefix + "x " + mecatlModulePrefix + "x/p\n" +
		" errors\n"
	if got, want := rootPackages(output), []string{mecatlModulePrefix + "/internal/adapter/microvm"}; !slices.Equal(got, want) {
		t.Fatalf("rootPackages = %v, want %v", got, want)
	}
	if got := rootPackages(serverkitModule + " " + serverkitModule + "/server\n"); len(got) != 0 {
		t.Fatalf("rootPackages of the module alone = %v, want none", got)
	}
}

// mcpBrokerContractAllowed reports whether a package of this repository may be in
// the closure of serverkit/mcpbroker: the engine, the session affinity contract of
// the contracts module, the agent credential holder, the identity broker contract
// and the package itself.
// Packages of other modules are outside this check.
func mcpBrokerContractAllowed(modulePath, importPath string) bool {
	if modulePath != mecatlModulePrefix && !strings.HasPrefix(modulePath, mecatlModulePrefix+"/") {
		return true
	}
	switch {
	case modulePath == serverClosureEngine:
		return true
	case importPath == sessionAffinityContract, importPath == sessionMCPBroker, importPath == sessionAgentCredential, importPath == identityBrokerContract:
		return true
	}
	return false
}

// mcpBrokerContractViolations returns the packages of this repository in the
// output of `go list -deps -f '{{.Module.Path}} {{.ImportPath}}'` that the MCP
// broker contract may not reach.
func mcpBrokerContractViolations(output string) []string {
	var found []string
	for line := range strings.SplitSeq(output, "\n") {
		modulePath, importPath, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || mcpBrokerContractAllowed(modulePath, importPath) {
			continue
		}
		found = append(found, importPath)
	}
	return found
}

// TestSessionMCPBrokerContractClosure is acceptance criterion 8 of #3196: the MCP
// broker contract (serverkit/mcpbroker) reaches no package of this repository
// outside the engine, the session affinity contract, the agent credential holder
// and the identity broker contract, so the root's MCP broker adapter and outside
// hosts can implement it without the rest of the serverkit module. The credential
// continuity types are not part of it: they are internal to the root's adapter
// (internal/adapter/mcpbroker/continuity.go).
func TestSessionMCPBrokerContractClosure(t *testing.T) {
	repo := repoRoot(t)
	paths, modules := closureImportPaths(t, filepath.Join(repo, "serverkit"), "./mcpbroker")
	var pairs strings.Builder
	for _, importPath := range paths {
		pairs.WriteString(modules[importPath] + " " + importPath + "\n")
	}
	if !strings.Contains(pairs.String(), " "+sessionMCPBroker+"\n") {
		t.Fatalf("go list -deps ./mcpbroker did not list %s; the guard would pass vacuously", sessionMCPBroker)
	}
	if found := mcpBrokerContractViolations(pairs.String()); len(found) > 0 {
		t.Fatalf("serverkit/mcpbroker reaches %v; the MCP broker contract may reach only engine/*, %s, %s and %s", found, sessionAffinityContract, sessionAgentCredential, identityBrokerContract)
	}
}

// TestSessionMCPBrokerContractRejectsOtherPackages is the negative control of the
// test above: another session package, a root package and a package of the
// identity broker other than its contract are rejected.
func TestSessionMCPBrokerContractRejectsOtherPackages(t *testing.T) {
	allowed := serverkitModule + " " + sessionMCPBroker + "\n" +
		serverkitModule + " " + sessionAgentCredential + "\n" +
		serverClosureEngine + " " + serverClosureEngine + "/port\n" +
		contractsModule + " " + sessionAffinityContract + "\n" +
		identityBrokerRoot + " " + identityBrokerContract + "\n" +
		"google.golang.org/grpc google.golang.org/grpc\n"
	if got := mcpBrokerContractViolations(allowed); len(got) != 0 {
		t.Fatalf("the allowed closure was rejected: %v", got)
	}
	for name, line := range map[string]string{
		"another serverkit package": serverkitModule + " " + serverkitModule + "/server",
		"a root package":            mecatlModulePrefix + " " + mecatlModulePrefix + "/internal/adapter/mcpbroker",
		"the identity broker root":  identityBrokerRoot + " " + identityBrokerRoot,
		"another contracts package": contractsModule + " " + contractsModule + "/gen/go/mecatl/v1",
		"another repository module": mecatlModulePrefix + "/adapters " + mecatlModulePrefix + "/adapters/jsonlstore",
	} {
		t.Run(name, func(t *testing.T) {
			got := mcpBrokerContractViolations(allowed + line + "\n")
			if len(got) != 1 {
				t.Fatalf("violations = %v, want exactly the package of %q", got, line)
			}
		})
	}
}
