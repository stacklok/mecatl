package apicheck

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The tests of the session server package (serverkit/server) build in the session
// module (#3093, #3195, #3196): a module that the root module imports cannot
// require the root module in return. So the server's tests must reach no package
// of the root module. This ratchet is the test-build sibling of TestServerImportClosure
// (server_closure_test.go) and records what they reach today in
// testdata/server_test_closure.txt. The file can only shrink: a root-module package
// that is not listed fails the test, and so does a listed package the tests no
// longer reach, so a PR that removes an import deletes the matching lines in the
// same change.
//
// The last root-dependent test moved to the root integration package
// (internal/serverintegration, #3195), and the root packages the server's
// non-test build reached moved with it into the serverkit module (#3196), so the
// file lists nothing. A listed package the non-test build does not reach
// (testdata/server_closure.txt) fails the test, so no test may start needing a
// root package of its own again, not even by a line added by hand.
// TestServerkitModuleReachesNoRootPackage (session_module_contract_test.go) checks
// the whole module, and .github/scripts/server-tests-standalone.sh (task
// test:server-tests-standalone) builds it with GOWORK=off.
//
// Only packages of the root module count. The other modules of this repository
// the module may require (engine, contracts, identitybroker, and what they bring;
// .github/scripts/server-tests-standalone.sh holds the list) and
// third-party modules are not listed here (the non-test closure test lists them). The server package itself and everything
// under serverkit/server/ (the servertest fixtures) belong to the serverkit module,
// so they do not count either.
//
// The query is the one a reader can run by hand from the root of a checkout. It
// covers the internal and the external test package of the server, and is pinned to
// linux/amd64 without cgo like the non-test query, so the answer is the same on a
// laptop and on CI.
//
//	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOWORK="$PWD/go.work" go list -test -deps \
//	  -f '{{if and (not .Standard) .Module}}{{.Module.Path}} {{.ImportPath}}{{end}}' \
//	  ./serverkit/server/...

const serverTestClosureFile = "testdata/server_test_closure.txt"

// classifyTestClosurePackage maps one `go list -test -deps` line (module path,
// import path) to an allowlist entry. ok is false for packages the module may
// require (every module but the root) and for the server's own packages. The
// import path may carry the " [pkg.test]" suffix that go list gives a package it
// rebuilds for a test binary; the suffix is dropped, so the package counts once.
func classifyTestClosurePackage(modulePath, importPath string) (e closureEntry, ok bool) {
	importPath, _, _ = strings.Cut(importPath, " [")
	if modulePath != serverClosureRoot {
		return closureEntry{}, false
	}
	// The server and its test packages: server, server_test and the generated
	// server.test main, plus the packages below it, which move with it.
	if importPath == serverClosurePackage || importPath == serverClosurePackage+"_test" ||
		importPath == serverClosurePackage+".test" || strings.HasPrefix(importPath, serverClosurePackage+"/") {
		return closureEntry{}, false
	}
	return closureEntry{kind: kindRepo, name: strings.TrimPrefix(importPath, serverClosureRoot+"/")}, true
}

// testClosureFromGoList turns the output of the query above, one tab-separated
// "module<TAB>import path<TAB>dir" line per package, into allowlist entries in the
// order go list gave them. It also returns the directories of the packages of this
// repository, which the caller reads so the test cache sees them.
func testClosureFromGoList(output string) (reached []closureEntry, dirs []string) {
	seen := make(map[string]bool)
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Split(strings.TrimSpace(line), "\t")
		if len(fields) != 3 {
			continue
		}
		modulePath, importPath, dir := fields[0], fields[1], fields[2]
		if modulePath == serverClosureRoot || strings.HasPrefix(modulePath, serverClosureRoot+"/") {
			dirs = append(dirs, dir)
		}
		e, ok := classifyTestClosurePackage(modulePath, importPath)
		if !ok || seen[e.key()] {
			continue
		}
		seen[e.key()] = true
		reached = append(reached, e)
	}
	return reached, dirs
}

// testClosureProblems words the failures for the root-module packages the server's
// tests reach without the allowlist listing them (added) and the lines they no
// longer reach (stale).
func testClosureProblems(added, stale []closureEntry) []string {
	var problems []string
	for _, e := range added {
		problems = append(problems, fmt.Sprintf("the server tests reach root-module package %s, which %s does not list. The server tests must build in a module of their own (#3195), so remove the import, move the test that needs it to internal/serverintegration, or replace the import with a module-side fake. Adding the line by hand does not help: a package the server's non-test build does not reach is rejected too (-update never adds)", e.name, serverTestClosureFile))
	}
	for _, e := range stale {
		problems = append(problems, fmt.Sprintf("%s lists %s, which the server tests no longer reach; delete the line (go test ./internal/apicheck -run TestServerTestImportClosure -update does it)", serverTestClosureFile, e.name))
	}
	return problems
}

// testOnlyClosureLines returns the allowlist lines that the server's non-test
// build does not reach: root packages only the tests would need. After #3195 there
// are none, because such a package would stay in the root module at the cut and
// the server's tests could not build in a module of their own.
func testOnlyClosureLines(allowed, nonTest []closureEntry) []closureEntry {
	testOnly, _ := compareClosure(nonTest, allowed)
	return testOnly
}

// testOnlyClosureProblems words the failure for those lines.
func testOnlyClosureProblems(testOnly []closureEntry) []string {
	var problems []string
	for _, e := range testOnly {
		problems = append(problems, fmt.Sprintf("%s lists %s, which the server's non-test build does not reach (%s does not list it): only the server tests would need it, and it would stay in the root module at the cut (#3196). Move the test that needs it to internal/serverintegration, or replace the import with a module-side fake", serverTestClosureFile, e.name, serverClosureFile))
	}
	return problems
}

// serverTestClosure lists the root-module packages the tests of the server reach.
func serverTestClosure(t *testing.T) []closureEntry {
	t.Helper()
	repo := repoRoot(t)
	cmd := checkoutGoCommand(repo, repo, "list", "-test", "-deps",
		"-f", "{{if and (not .Standard) .Module}}{{.Module.Path}}\t{{.ImportPath}}\t{{.Dir}}{{end}}",
		"./serverkit/server/...")
	cmd.Env = append(cmd.Env, "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -test -deps ./serverkit/server/...: %v\n%s", err, stderr.String())
	}
	reached, dirs := testClosureFromGoList(string(output))
	if len(dirs) == 0 {
		// With the allowlist empty, a query that lists nothing would pass the ratchet
		// without checking anything.
		t.Fatalf("go list -test -deps ./serverkit/server/... listed no package of this repository; the ratchet would pass vacuously")
	}
	for _, dir := range dirs {
		readSources(t, dir)
	}
	readSources(t, repo) // go.mod and go.work: the module graph the query resolves
	return reached
}

// TestServerTestImportClosure is the ratchet described at the top of this file.
// `go test ./internal/apicheck -run TestServerTestImportClosure -update` deletes
// stale lines; it never adds one, so every addition is a hand-written, reviewed line.
func TestServerTestImportClosure(t *testing.T) {
	path := filepath.FromSlash(serverTestClosureFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", serverTestClosureFile, err)
	}
	allowed, err := parseServerClosure(data)
	if err != nil {
		t.Fatalf("%s: %v", serverTestClosureFile, err)
	}
	for _, e := range allowed {
		if e.kind != kindRepo {
			t.Fatalf("%s: %s is not a root-module package line (\"repo <path>\")", serverTestClosureFile, e.key())
		}
	}
	nonTestData, err := os.ReadFile(filepath.FromSlash(serverClosureFile))
	if err != nil {
		t.Fatalf("read %s: %v", serverClosureFile, err)
	}
	nonTest, err := parseServerClosure(nonTestData)
	if err != nil {
		t.Fatalf("%s: %v", serverClosureFile, err)
	}
	for _, problem := range testOnlyClosureProblems(testOnlyClosureLines(allowed, nonTest)) {
		t.Error(problem)
	}
	reached := serverTestClosure(t)
	added, stale := compareClosure(allowed, reached)

	t.Logf("server test closure: %d root-module packages outside the server, %d listed", len(reached), len(allowed))

	if mayPruneClosure(updateBaselines(), added, stale) {
		if err := os.WriteFile(path, dropClosureLines(data, stale), 0o644); err != nil {
			t.Fatalf("write %s: %v", serverTestClosureFile, err)
		}
		t.Logf("removed %d stale lines from %s", len(stale), serverTestClosureFile)
		return
	}
	for _, problem := range testClosureProblems(added, stale) {
		t.Error(problem)
	}
}

// goListLine builds one line of the query output.
func goListLine(module, importPath string) string {
	return module + "\t" + importPath + "\t/src/" + importPath + "\n"
}

// TestTestClosureFromGoList pins what the query output is turned into: the rows a
// test build adds (suffixed variants, the server's own packages, the generated
// main) and the rows that are not the root module's.
func TestTestClosureFromGoList(t *testing.T) {
	root := serverClosureRoot
	output := goListLine(root, root+"/internal/adapter/skills") +
		// A package rebuilt for the server's test binary counts once, under its plain path.
		goListLine(root, root+"/internal/adapter/microvm [github.com/stacklok/mecatl/serverkit/server.test]") +
		goListLine(root, root+"/internal/adapter/microvm") +
		// The server, its two test packages, the generated main, and the fixtures below it.
		goListLine(serverClosureSession, serverClosurePackage) +
		goListLine(serverClosureSession, serverClosurePackage+" [github.com/stacklok/mecatl/serverkit/server.test]") +
		goListLine(serverClosureSession, serverClosurePackage+"_test [github.com/stacklok/mecatl/serverkit/server.test]") +
		goListLine(serverClosureSession, serverClosurePackage+".test") +
		goListLine(serverClosureSession, serverClosurePackage+"/servertest") +
		// A package that moved with the server into the serverkit module.
		goListLine(serverClosureSession, serverClosureSession+"/mcpbroker") +
		// Other modules of the repository, and third-party modules, are allowed.
		goListLine(serverClosureEngine, serverClosureEngine+"/port") +
		goListLine(serverClosureContracts, serverClosureContracts+"/sessionaffinity") +
		goListLine(root+"/identitybroker", root+"/identitybroker/contract") +
		goListLine(root+"/authn/oidc", root+"/authn/oidc") +
		goListLine("github.com/stacklok/toolhive", "github.com/stacklok/toolhive/pkg/auth") +
		"not a package line\n"
	reached, dirs := testClosureFromGoList(output)
	want := []closureEntry{
		{kind: kindRepo, name: "internal/adapter/skills"},
		{kind: kindRepo, name: "internal/adapter/microvm"},
	}
	if !slices.Equal(reached, want) {
		t.Fatalf("reached = %+v, want %+v", reached, want)
	}
	// Every row of a module of this repository is read for the test cache, not only the listed ones.
	if len(dirs) != 13 {
		t.Fatalf("read %d directories (%v), want the 13 rows of modules of this repository", len(dirs), dirs)
	}
}

// TestTestClosureRejectsAnUnlistedRootPackage is the negative control (acceptance
// criterion 2 of #3195): a server test that starts importing a root-module package
// outside the allowlist makes the comparison fail, and so does a listed package
// the tests stopped importing.
func TestTestClosureRejectsAnUnlistedRootPackage(t *testing.T) {
	root := serverClosureRoot
	allowed, err := parseServerClosure([]byte("# header\nrepo internal/adapter/microvm\nrepo internal/adapter/skills\n"))
	if err != nil {
		t.Fatal(err)
	}
	keys := func(es []closureEntry) []string {
		var out []string
		for _, e := range es {
			out = append(out, e.key())
		}
		return out
	}
	base := goListLine(root, root+"/internal/adapter/microvm [github.com/stacklok/mecatl/serverkit/server.test]") +
		goListLine(root, root+"/internal/adapter/skills")
	for _, tt := range []struct {
		name                 string
		output               string
		wantAdded, wantStale []string
	}{
		{name: "the tests reach what is listed", output: base},
		{name: "a test file imports a root package that is not listed", output: base + goListLine(root, root+"/internal/adapter/osfs"), wantAdded: []string{"repo internal/adapter/osfs"}},
		{name: "the same import reached through a test variant", output: base + goListLine(root, root+"/internal/adapter/osfs [github.com/stacklok/mecatl/serverkit/server.test]"), wantAdded: []string{"repo internal/adapter/osfs"}},
		{name: "a test file imports a module the server module may require", output: base + goListLine(serverClosureEngine, serverClosureEngine+"/adapter/memfs") + goListLine(root+"/identitybroker", root+"/identitybroker/contract")},
		{name: "a listed package is no longer reached", output: goListLine(root, root+"/internal/adapter/skills"), wantStale: []string{"repo internal/adapter/microvm"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reached, _ := testClosureFromGoList(tt.output)
			added, stale := compareClosure(allowed, reached)
			if !slices.Equal(keys(added), tt.wantAdded) || !slices.Equal(keys(stale), tt.wantStale) {
				t.Fatalf("added=%v stale=%v, want added=%v stale=%v", keys(added), keys(stale), tt.wantAdded, tt.wantStale)
			}
			failed := len(testClosureProblems(added, stale)) > 0
			if wantFail := len(tt.wantAdded)+len(tt.wantStale) > 0; failed != wantFail {
				t.Fatalf("failure = %v, want %v", failed, wantFail)
			}
		})
	}
}

// TestTestClosureProblems pins what a failure says: the package, whether it was
// added or went stale, and the way out.
func TestTestClosureProblems(t *testing.T) {
	if got := testClosureProblems(nil, nil); len(got) != 0 {
		t.Fatalf("equal sets reported %v", got)
	}
	added := closureEntry{kind: kindRepo, name: "internal/adapter/osfs"}
	stale := closureEntry{kind: kindRepo, name: "internal/adapter/skills"}
	got := testClosureProblems([]closureEntry{added}, []closureEntry{stale})
	if len(got) != 2 ||
		!strings.Contains(got[0], "reach root-module package internal/adapter/osfs") || !strings.Contains(got[0], "internal/serverintegration") ||
		!strings.Contains(got[1], "lists internal/adapter/skills") || !strings.Contains(got[1], "delete the line") {
		t.Fatalf("problems = %q", got)
	}
}

// TestTestOnlyClosureLinesAreRejected is the negative control for the final
// allowlist (#3195): a line the server's non-test build also reaches passes, and a
// line only the tests would need fails, with a message that names the package and
// the way out.
func TestTestOnlyClosureLinesAreRejected(t *testing.T) {
	nonTest, err := parseServerClosure([]byte("repo internal/mcpbroker\nrepo internal/syscaller  # moves at the cut\nmodule google.golang.org/grpc\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name      string
		allowlist string
		want      []string
	}{
		{name: "every line is reached by the non-test build", allowlist: "repo internal/mcpbroker\nrepo internal/syscaller\n"},
		{name: "an empty allowlist", allowlist: "# header only\n"},
		{name: "a line only the tests reach", allowlist: "repo internal/mcpbroker\nrepo internal/adapter/microvm\n", want: []string{"internal/adapter/microvm"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			allowed, err := parseServerClosure([]byte(tt.allowlist))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range testOnlyClosureLines(allowed, nonTest) {
				got = append(got, e.name)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("test-only lines = %v, want %v", got, tt.want)
			}
			problems := testOnlyClosureProblems(testOnlyClosureLines(allowed, nonTest))
			if len(problems) != len(tt.want) {
				t.Fatalf("problems = %q, want %d", problems, len(tt.want))
			}
			for i, name := range tt.want {
				if !strings.Contains(problems[i], "lists "+name) || !strings.Contains(problems[i], "internal/serverintegration") {
					t.Fatalf("problem = %q, want it to name %s and the integration package", problems[i], name)
				}
			}
		})
	}
}
