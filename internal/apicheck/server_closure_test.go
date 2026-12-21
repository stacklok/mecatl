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

// The session server package (serverkit/server) left the root module for the
// serverkit module (#3093, #3196). An outside host builds it only while it reaches
// no package of the root module. This ratchet records what it reaches today in
// testdata/server_closure.txt. The file can only shrink: a package of this
// repository that is not listed fails the test, and so does such a line the
// server no longer reaches, so a PR that removes an import deletes the matching
// lines in the same change. Repository packages are listed one by one, whether
// they belong to the root module or to another module of the repository (engine
// aside), so a new package of the identity broker module fails the test like a new
// root package does. Third-party module lines are informative: a dependency bump that
// adds or drops a transitive module (a routine Renovate PR) is logged by the test
// and does not fail it, because nobody can run -update on a bot's branch. What the
// server imports from this repository is what must not grow.
//
// The packages of the serverkit module itself (the server and the packages that
// moved with it) are not listed: what they reach is. The numbers come from the
// same query a reader can run by hand from the root of a checkout (standard
// library, engine and the serverkit module's own packages are not counted). It is
// pinned to linux/amd64 without cgo: some dependencies (gopsutil and the packages
// it pulls in) bring different modules per platform, and the guard must give the
// same answer on a laptop and on CI.
//
//	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOWORK="$PWD/go.work" go list -deps \
//	  -f '{{if not .Standard}}{{.Module.Path}} {{.ImportPath}} {{.Dir}}{{end}}' \
//	  github.com/stacklok/mecatl/serverkit/server

const (
	serverClosurePackage = "github.com/stacklok/mecatl/serverkit/server"
	serverClosureRoot    = "github.com/stacklok/mecatl"
	serverClosureEngine  = "github.com/stacklok/mecatl/engine"
	// The serverkit module holds the server and the packages that moved with it.
	serverClosureSession = "github.com/stacklok/mecatl/serverkit"
	// The contracts module holds the generated Harness API code, the session-affinity
	// contract and two operator protocols (execution/v1, executor/v1) that are not
	// client contracts. The server requires it, like the engine and the identity
	// broker, and its packages stay listed one by one, so the server cannot start
	// importing an operator protocol unnoticed. Used by the module rows of
	// TestClassifyClosurePackage.
	serverClosureContracts = "github.com/stacklok/mecatl/contracts"
	serverClosureFile      = "testdata/server_closure.txt"
)

// closure entry kinds.
const (
	kindRepo     = "repo"     // a package of a module of this repository outside contracts/, by path relative to the repository
	kindContract = "contract" // a package under contracts/, of the root module or of its own module (the driver)
	kindModule   = "module"   // a third-party module path
)

// closureEntry is one line of the allowlist: "<kind> <name>  # optional note".
type closureEntry struct {
	kind, name, note string
}

func (e closureEntry) key() string { return e.kind + " " + e.name }

// compareClosure returns the entries the server reaches that the allowlist does
// not list (added) and the allowlist entries the server no longer reaches
// (stale). Both are sorted by key.
func compareClosure(allowed, reached []closureEntry) (added, stale []closureEntry) {
	allowedKeys := make(map[string]bool, len(allowed))
	for _, e := range allowed {
		allowedKeys[e.key()] = true
	}
	reachedKeys := make(map[string]bool, len(reached))
	for _, e := range reached {
		reachedKeys[e.key()] = true
		if !allowedKeys[e.key()] {
			added = append(added, e)
		}
	}
	for _, e := range allowed {
		if !reachedKeys[e.key()] {
			stale = append(stale, e)
		}
	}
	byKey := func(a, b closureEntry) int { return strings.Compare(a.key(), b.key()) }
	slices.SortFunc(added, byKey)
	slices.SortFunc(stale, byKey)
	return added, stale
}

// classifyClosurePackage maps one `go list` line (module path, import path) to an
// allowlist entry. ok is false for the packages of the serverkit module, the
// server's own, and for engine packages: the engine module is bounded by its own
// layering test.
func classifyClosurePackage(modulePath, importPath string) (e closureEntry, ok bool) {
	if modulePath == serverClosureEngine || modulePath == serverClosureSession || importPath == serverClosurePackage {
		return closureEntry{}, false
	}
	// A package of the root module, or of another module of this repository
	// (go.work), is listed by its path relative to the repository: another
	// module's packages count like root packages, one by one, so reaching a new
	// one fails the test instead of hiding behind its module's line.
	if modulePath != serverClosureRoot && !strings.HasPrefix(modulePath, serverClosureRoot+"/") {
		return closureEntry{kind: kindModule, name: modulePath}, true
	}
	rel := strings.TrimPrefix(importPath, serverClosureRoot+"/")
	if strings.HasPrefix(rel, "contracts/") {
		return closureEntry{kind: kindContract, name: rel}, true
	}
	return closureEntry{kind: kindRepo, name: rel}, true
}

// parseClosureLine parses one allowlist line. isEntry is false for blank lines and
// for lines that only hold a comment.
func parseClosureLine(line string) (e closureEntry, isEntry bool, err error) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return closureEntry{}, false, nil
	}
	body, note, _ := strings.Cut(line, "#")
	fields := strings.Fields(body)
	if len(fields) != 2 {
		return closureEntry{}, false, fmt.Errorf("want \"<kind> <name>\", got %q", line)
	}
	switch fields[0] {
	case kindRepo, kindContract, kindModule:
	default:
		return closureEntry{}, false, fmt.Errorf("unknown kind %q", fields[0])
	}
	return closureEntry{kind: fields[0], name: fields[1], note: strings.TrimSpace(note)}, true, nil
}

// parseServerClosure reads the allowlist. A duplicate entry is an error: the
// comparison works on sets and would hide it.
func parseServerClosure(data []byte) ([]closureEntry, error) {
	var entries []closureEntry
	seen := make(map[string]bool)
	for n, line := range slices.All(strings.Split(string(data), "\n")) {
		e, isEntry, err := parseClosureLine(line)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n+1, err)
		}
		if !isEntry {
			continue
		}
		if seen[e.key()] {
			return nil, fmt.Errorf("line %d: duplicate entry %s", n+1, e.key())
		}
		seen[e.key()] = true
		entries = append(entries, e)
	}
	return entries, nil
}

// dropClosureLines returns data without the lines that hold one of the stale
// entries. Every other line, comments and blank lines included, is kept as it is.
func dropClosureLines(data []byte, stale []closureEntry) []byte {
	staleKeys := make(map[string]bool, len(stale))
	for _, e := range stale {
		staleKeys[e.key()] = true
	}
	var out []string
	for line := range strings.SplitSeq(string(data), "\n") {
		if e, isEntry, err := parseClosureLine(line); err == nil && isEntry && staleKeys[e.key()] {
			continue
		}
		out = append(out, line)
	}
	return []byte(strings.Join(out, "\n"))
}

// mayPruneClosure is the -update rule: lines are only ever removed, so -update
// rewrites the file when the server reaches nothing new and some line went stale.
func mayPruneClosure(update bool, added, stale []closureEntry) bool {
	return update && len(added) == 0 && len(stale) > 0
}

// closureProblems words the failures for the entries the server reaches without
// the allowlist listing them (added) and the lines it no longer reaches (stale).
func closureProblems(added, stale []closureEntry) []string {
	var problems []string
	for _, e := range added {
		problems = append(problems, fmt.Sprintf("server closure reaches %s %s; if intentional, add it to %s by hand and say why in the PR (-update never adds)", e.kind, e.name, serverClosureFile))
	}
	for _, e := range stale {
		problems = append(problems, fmt.Sprintf("%s lists %s %s, which the server no longer reaches; delete the line (go test ./internal/apicheck -run TestServerImportClosure -update does it)", serverClosureFile, e.kind, e.name))
	}
	return problems
}

// serverClosure lists what the server package reaches, as allowlist entries.
func serverClosure(t *testing.T) []closureEntry {
	t.Helper()
	repo := repoRoot(t)
	cmd := checkoutGoCommand(repo, repo, "list", "-deps",
		"-f", "{{if not .Standard}}{{.Module.Path}} {{.ImportPath}} {{.Dir}}{{end}}",
		serverClosurePackage)
	cmd.Env = append(cmd.Env, "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps %s: %v\n%s", serverClosurePackage, err, stderr.String())
	}
	seen := make(map[string]bool)
	var reached []closureEntry
	for line := range strings.SplitSeq(string(output), "\n") {
		fields := strings.SplitN(strings.TrimSpace(line), " ", 3)
		if len(fields) != 3 {
			continue
		}
		modulePath, importPath, dir := fields[0], fields[1], fields[2]
		if modulePath == serverClosureRoot || strings.HasPrefix(modulePath, serverClosureRoot+"/") {
			// The server, the serverkit module and the packages they import from this checkout.
			readSources(t, dir)
		}
		e, ok := classifyClosurePackage(modulePath, importPath)
		if !ok {
			continue
		}
		if !seen[e.key()] {
			seen[e.key()] = true
			reached = append(reached, e)
		}
	}
	readSources(t, repo) // go.mod and go.work: the module graph the query resolves
	return reached
}

// readSources reads the Go sources of dir (or go.mod and go.work when dir is the
// checkout root). The go list subprocess is invisible to the test cache, which
// tracks only the files the test process itself opens, so without this a cached PASS
// would survive an edit of the server's imports. Reading the files makes the cache
// key depend on them.
func readSources(t *testing.T, dir string) {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatalf("glob %s: %v", dir, err)
	}
	if dir == repoRoot(t) {
		names = []string{filepath.Join(dir, "go.mod"), filepath.Join(dir, "go.work")}
	}
	for _, name := range names {
		if _, err := os.ReadFile(name); err != nil && !os.IsNotExist(err) {
			t.Fatalf("read %s: %v", name, err)
		}
	}
}

// splitDrift separates the drift that fails the test (repository packages and contracts)
// from the drift that is only reported (third-party modules).
func splitDrift(entries []closureEntry) (fatal, informative []closureEntry) {
	for _, e := range entries {
		if e.kind == kindModule {
			informative = append(informative, e)
		} else {
			fatal = append(fatal, e)
		}
	}
	return fatal, informative
}

func countKind(entries []closureEntry, kind string) int {
	n := 0
	for _, e := range entries {
		if e.kind == kind {
			n++
		}
	}
	return n
}

// TestServerImportClosure is the ratchet described at the top of this file.
// `go test ./internal/apicheck -run TestServerImportClosure -update` deletes stale
// lines; it never adds one, so every addition is a hand-written, reviewed line.
func TestServerImportClosure(t *testing.T) {
	path := filepath.FromSlash(serverClosureFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", serverClosureFile, err)
	}
	allowed, err := parseServerClosure(data)
	if err != nil {
		t.Fatalf("%s: %v", serverClosureFile, err)
	}
	reached := serverClosure(t)
	added, stale := compareClosure(allowed, reached)
	fatalAdded, moduleAdded := splitDrift(added)
	fatalStale, moduleStale := splitDrift(stale)

	t.Logf("server closure: %d repo packages, %d contract packages, %d third-party modules",
		countKind(reached, kindRepo), countKind(reached, kindContract), countKind(reached, kindModule))

	if mayPruneClosure(updateBaselines(), fatalAdded, stale) {
		if err := os.WriteFile(path, dropClosureLines(data, stale), 0o644); err != nil {
			t.Fatalf("write %s: %v", serverClosureFile, err)
		}
		t.Logf("removed %d stale lines from %s", len(stale), serverClosureFile)
		return
	}

	for _, e := range moduleAdded {
		t.Logf("note: the server closure now reaches module %s, which %s does not list; add the line when convenient", e.name, serverClosureFile)
	}
	for _, e := range moduleStale {
		t.Logf("note: %s lists module %s, which the server no longer reaches; delete the line when convenient", serverClosureFile, e.name)
	}
	for _, problem := range closureProblems(fatalAdded, fatalStale) {
		t.Error(problem)
	}
}

func TestCompareClosure(t *testing.T) {
	a := closureEntry{kind: kindRepo, name: "internal/a"}
	b := closureEntry{kind: kindRepo, name: "internal/b"}
	c := closureEntry{kind: kindModule, name: "example.com/c"}
	keys := func(es []closureEntry) []string {
		var out []string
		for _, e := range es {
			out = append(out, e.key())
		}
		return out
	}
	tests := []struct {
		name                 string
		allowed, reached     []closureEntry
		wantAdded, wantStale []string
	}{
		{name: "equal sets", allowed: []closureEntry{a, c}, reached: []closureEntry{c, a}},
		{name: "a new entry", allowed: []closureEntry{a}, reached: []closureEntry{a, b}, wantAdded: []string{"repo internal/b"}},
		{name: "a stale entry", allowed: []closureEntry{a, c}, reached: []closureEntry{a}, wantStale: []string{"module example.com/c"}},
		{name: "both at once", allowed: []closureEntry{a, c}, reached: []closureEntry{a, b}, wantAdded: []string{"repo internal/b"}, wantStale: []string{"module example.com/c"}},
		{name: "same name, different kind", allowed: []closureEntry{{kind: kindRepo, name: "x"}}, reached: []closureEntry{{kind: kindContract, name: "x"}}, wantAdded: []string{"contract x"}, wantStale: []string{"repo x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			added, stale := compareClosure(tt.allowed, tt.reached)
			if !slices.Equal(keys(added), tt.wantAdded) || !slices.Equal(keys(stale), tt.wantStale) {
				t.Fatalf("added=%v stale=%v, want added=%v stale=%v", keys(added), keys(stale), tt.wantAdded, tt.wantStale)
			}
		})
	}
}

func TestClassifyClosurePackage(t *testing.T) {
	tests := []struct {
		module, pkg string
		want        closureEntry
		wantOK      bool
	}{
		{serverClosureSession, serverClosurePackage, closureEntry{}, false},
		// The packages that moved with the server are the module's own.
		{serverClosureSession, serverClosureSession + "/mcpbroker", closureEntry{}, false},
		{serverClosureSession, serverClosureSession + "/agentcredential", closureEntry{}, false},
		// A root package of the same name is not: it fails the test unless listed.
		{serverClosureRoot, serverClosureRoot + "/internal/mcpbroker", closureEntry{kind: kindRepo, name: "internal/mcpbroker"}, true},
		{serverClosureEngine, serverClosureEngine + "/port", closureEntry{}, false},
		{serverClosureRoot, serverClosureRoot + "/internal/adapter/skills", closureEntry{kind: kindRepo, name: "internal/adapter/skills"}, true},
		{serverClosureRoot, serverClosureRoot + "/mcp/oauthlogin", closureEntry{kind: kindRepo, name: "mcp/oauthlogin"}, true},
		{serverClosureRoot, serverClosureRoot + "/contracts/sessionaffinity", closureEntry{kind: kindContract, name: "contracts/sessionaffinity"}, true},
		// The contracts module (#3190): its packages are listed as contract entries too.
		{serverClosureContracts, serverClosureContracts + "/sessionaffinity", closureEntry{kind: kindContract, name: "contracts/sessionaffinity"}, true},
		{serverClosureContracts, serverClosureContracts + "/gen/go/mecatl/v1", closureEntry{kind: kindContract, name: "contracts/gen/go/mecatl/v1"}, true},
		// An operator protocol of the same module is a new, failing entry unless listed.
		{serverClosureContracts, serverClosureContracts + "/gen/go/mecatl/execution/v1", closureEntry{kind: kindContract, name: "contracts/gen/go/mecatl/execution/v1"}, true},
		{serverClosureRoot + "/adapters", serverClosureRoot + "/adapters/x", closureEntry{kind: kindRepo, name: "adapters/x"}, true},
		{serverClosureRoot + "/provider/openai", serverClosureRoot + "/provider/openai", closureEntry{kind: kindRepo, name: "provider/openai"}, true},
		{serverClosureRoot + "/identitybroker", serverClosureRoot + "/identitybroker/contract", closureEntry{kind: kindRepo, name: "identitybroker/contract"}, true},
		{serverClosureRoot + "/contracts/gen/go/mecatl/driver", serverClosureRoot + "/contracts/gen/go/mecatl/driver", closureEntry{kind: kindContract, name: "contracts/gen/go/mecatl/driver"}, true},
		{"github.com/stacklok/mecatlx", "github.com/stacklok/mecatlx/p", closureEntry{kind: kindModule, name: "github.com/stacklok/mecatlx"}, true},
		{"github.com/stacklok/toolhive", "github.com/stacklok/toolhive/pkg/auth", closureEntry{kind: kindModule, name: "github.com/stacklok/toolhive"}, true},
	}
	for _, tt := range tests {
		got, ok := classifyClosurePackage(tt.module, tt.pkg)
		if ok != tt.wantOK || got != tt.want {
			t.Errorf("classify(%s, %s) = %+v, %v; want %+v, %v", tt.module, tt.pkg, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestParseServerClosure(t *testing.T) {
	got, err := parseServerClosure([]byte("# header\n\nrepo     internal/a  # PR 2\nmodule   example.com/m\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := []closureEntry{{kind: kindRepo, name: "internal/a", note: "PR 2"}, {kind: kindModule, name: "example.com/m"}}
	if !slices.Equal(got, want) {
		t.Fatalf("parsed %+v, want %+v", got, want)
	}
	for name, bad := range map[string]string{
		"an unknown kind":          "bogus x\n",
		"a line without a name":    "repo\n",
		"a line with three fields": "repo a b\n",
		"a duplicate entry":        "repo a\nrepo a  # again\n",
	} {
		if _, err := parseServerClosure([]byte(bad)); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
	if got, err := parseServerClosure(nil); err != nil || len(got) != 0 {
		t.Fatalf("an empty file parsed to %+v, %v; want no entries", got, err)
	}
}

// TestDropClosureLines pins the -update rewrite: only the stale entry lines go,
// and headers, blank lines and the notes of the kept entries stay as they were.
func TestDropClosureLines(t *testing.T) {
	in := "# header\n\nrepo     internal/a  # keep me\nrepo     internal/b\nmodule   example.com/m\n"
	got := string(dropClosureLines([]byte(in), []closureEntry{{kind: kindRepo, name: "internal/b"}}))
	if want := "# header\n\nrepo     internal/a  # keep me\nmodule   example.com/m\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if same := string(dropClosureLines([]byte(in), nil)); same != in {
		t.Fatalf("no stale entries must leave the file byte-identical, got %q", same)
	}
	// A different kind with the same name is not the stale entry.
	if kept := string(dropClosureLines([]byte("contract x\n"), []closureEntry{{kind: kindRepo, name: "x"}})); kept != "contract x\n" {
		t.Fatalf("dropped a line of another kind: %q", kept)
	}
}

// TestClosureProblems pins what a failure says: the package, whether it was added
// or went stale, and the way out.
func TestClosureProblems(t *testing.T) {
	if got := closureProblems(nil, nil); len(got) != 0 {
		t.Fatalf("equal sets reported %v", got)
	}
	added := closureEntry{kind: kindRepo, name: "internal/adapter/kubernetes"}
	stale := closureEntry{kind: kindModule, name: "example.com/gone"}
	got := closureProblems([]closureEntry{added}, []closureEntry{stale})
	if len(got) != 2 ||
		!strings.Contains(got[0], "reaches repo internal/adapter/kubernetes") || !strings.Contains(got[0], "add it to testdata/server_closure.txt by hand") ||
		!strings.Contains(got[1], "lists module example.com/gone") || !strings.Contains(got[1], "delete the line") {
		t.Fatalf("problems = %q", got)
	}
}

func TestMayPruneClosure(t *testing.T) {
	one := []closureEntry{{kind: kindRepo, name: "x"}}
	for _, tt := range []struct {
		name         string
		update       bool
		added, stale []closureEntry
		want         bool
	}{
		{"update with a stale line", true, nil, one, true},
		{"update with an addition only", true, one, nil, false},
		{"update with an addition and a stale line", true, one, one, false},
		{"update with nothing to do", true, nil, nil, false},
		{"a plain run never rewrites", false, nil, one, false},
	} {
		if got := mayPruneClosure(tt.update, tt.added, tt.stale); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestSplitDrift(t *testing.T) {
	entries := []closureEntry{
		{kind: kindRepo, name: "internal/a"},
		{kind: kindModule, name: "example.com/m"},
		{kind: kindContract, name: "contracts/c"},
	}
	fatal, informative := splitDrift(entries)
	if len(fatal) != 2 || fatal[0].name != "internal/a" || fatal[1].name != "contracts/c" {
		t.Fatalf("fatal = %+v, want the repo and contract entries", fatal)
	}
	if len(informative) != 1 || informative[0].name != "example.com/m" {
		t.Fatalf("informative = %+v, want only the module entry", informative)
	}
}
