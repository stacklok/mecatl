package apicheck

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	mecatlModulePrefix = "github.com/stacklok/mecatl"
	contractsModule    = mecatlModulePrefix + "/contracts"
	driverModule       = contractsModule + "/gen/go/mecatl/driver"
)

// goModFile is the part of `go mod edit -json` output this guard reads.
type goModFile struct {
	Module  struct{ Path string }
	Require []struct {
		Path    string
		Version string
	}
	Replace []struct{ Old struct{ Path string } }
}

// mecatlRequirements returns the requirements of mod that name a module of this
// repository: the root module or any module below it.
func mecatlRequirements(mod goModFile) []string {
	var found []string
	for _, requirement := range mod.Require {
		if requirement.Path == mecatlModulePrefix || strings.HasPrefix(requirement.Path, mecatlModulePrefix+"/") {
			found = append(found, requirement.Path)
		}
	}
	return found
}

// readGoMod parses a go.mod file with the go tool, so a requirement written in a
// block, with a comment or in any other legal form is seen as the tool sees it.
func readGoMod(t *testing.T, repo, path string) goModFile {
	t.Helper()
	// The go tool reads the file in a child process, which the test cache does not
	// see; read it here so a cached PASS does not outlive an edit of the go.mod.
	if _, err := os.ReadFile(path); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	cmd := checkoutGoCommand(repo, repo, "mod", "edit", "-json", path)
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go mod edit -json %s: %v", path, err)
	}
	var mod goModFile
	if err := json.Unmarshal(output, &mod); err != nil {
		t.Fatalf("parse go mod edit -json output for %s: %v", path, err)
	}
	return mod
}

// TestContractsModuleRequiresNoMecatlModule keeps the contracts module a leaf. The
// session server module (#3093) requires it, and the root module requires the
// server, so a contracts requirement on the root or on any sibling module would
// close a cycle. Workspace mode hides such a requirement because it resolves every
// sibling from the checkout; only go.mod shows it.
func TestContractsModuleRequiresNoMecatlModule(t *testing.T) {
	repo := repoRoot(t)
	mod := readGoMod(t, repo, filepath.Join(repo, "contracts", "go.mod"))
	if mod.Module.Path != contractsModule {
		t.Fatalf("contracts/go.mod declares module %q, want %q", mod.Module.Path, contractsModule)
	}
	if found := mecatlRequirements(mod); len(found) > 0 {
		t.Fatalf("contracts/go.mod requires %v; the contracts module must not require any %s module", found, mecatlModulePrefix)
	}
}

// TestContractsModuleResolvesWithoutTheWorkspace catches what go.mod alone cannot: in
// workspace mode a Go file under contracts/ can import another mecatl package with no
// require line, and build, test and `task deps:sync` still pass. With GOWORK=off the
// module resolves only what its go.mod declares, so the import fails here instead of at
// publication. The module graph and the package closure, tests included, must hold no
// other mecatl module.
func TestContractsModuleResolvesWithoutTheWorkspace(t *testing.T) {
	repo := repoRoot(t)
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = filepath.Join(repo, "contracts")
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=readonly")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("GOWORK=off go %s in contracts/: %v\n%s", strings.Join(args, " "), err, output)
		}
		return string(output)
	}
	for _, line := range strings.Fields(run("list", "-deps", "-test", "-f", "{{with .Module}}{{.Path}}{{end}}", "./...")) {
		if line != contractsModule && (line == mecatlModulePrefix || strings.HasPrefix(line, mecatlModulePrefix+"/")) {
			t.Fatalf("contracts/ reaches the module %s without the workspace; the contracts module must be a leaf", line)
		}
	}
	for _, line := range strings.Split(run("list", "-m", "all"), "\n") {
		path, _, _ := strings.Cut(line, " ")
		if path != contractsModule && (path == mecatlModulePrefix || strings.HasPrefix(path, mecatlModulePrefix+"/")) {
			t.Fatalf("the contracts module graph holds %s; it must hold no other mecatl module", path)
		}
	}
}

// TestMecatlRequirementsRejectsSiblings is the negative control of the test above:
// the check must fire on an engine requirement, on the root, and on a block-form
// requirement, and must stay quiet for third-party modules.
func TestMecatlRequirementsRejectsSiblings(t *testing.T) {
	repo := repoRoot(t)
	tests := []struct {
		name string
		body string
		want []string
	}{
		{"engine", "require " + mecatlModulePrefix + "/engine v0.20.0\n", []string{mecatlModulePrefix + "/engine"}},
		{"root", "require " + mecatlModulePrefix + " v0.0.52\n", []string{mecatlModulePrefix}},
		{"driver in a block", "require (\n\t" + driverModule + " v0.1.1\n\tgoogle.golang.org/grpc v1.85.0\n)\n", []string{driverModule}},
		{"third party only", "require google.golang.org/grpc v1.85.0\n", nil},
		{"lookalike prefix", "require " + mecatlModulePrefix + "x/other v0.1.0\n", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "go.mod")
			if err := os.WriteFile(path, []byte("module "+contractsModule+"\n\ngo 1.27\n\n"+tt.body), 0o600); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
			got := mecatlRequirements(readGoMod(t, repo, path))
			if !slices.Equal(got, tt.want) {
				t.Fatalf("mecatlRequirements = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestContractPackagesBelongToTheirModules pins which module serves each contract
// package. The Harness API, the session-affinity contract and the execution
// protocols are one module; the store driver protocol stays its own nested module
// under the adapters policy. A package that fell back to the root module would
// again make the server depend on the root.
func TestContractPackagesBelongToTheirModules(t *testing.T) {
	repo := repoRoot(t)
	want := map[string]string{
		contractsModule + "/gen/go/mecatl/v1":           contractsModule,
		contractsModule + "/gen/go/mecatl/execution/v1": contractsModule,
		contractsModule + "/gen/go/mecatl/executor/v1":  contractsModule,
		contractsModule + "/sessionaffinity":            contractsModule,
		driverModule + "/v1":                            driverModule,
	}
	var patterns []string
	for pkg := range want {
		patterns = append(patterns, pkg)
	}
	slices.Sort(patterns)

	cmd := checkoutGoCommand(repo, repo, append([]string{"list", "-f", "{{.ImportPath}} {{.Module.Path}}"}, patterns...)...)
	// Parse stdout only: on a cold module cache go writes "go: downloading ..."
	// progress lines to stderr.
	var stderr strings.Builder
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list %s: %v\n%s%s", strings.Join(patterns, " "), err, output, stderr.String())
	}
	got := make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Fatalf("unexpected go list line %q in\n%s", line, output)
		}
		got[fields[0]] = fields[1]
	}
	for pkg, module := range want {
		if got[pkg] != module {
			t.Errorf("package %s is served by module %q, want %q", pkg, got[pkg], module)
		}
	}
}
