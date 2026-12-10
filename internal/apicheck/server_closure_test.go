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

// The session server package (internal/adapter/server) is meant to leave the root
// module (#3093). That works only when it stops reaching the rest of the root
// module. This ratchet records what it reaches today in
// testdata/server_closure.txt. The file can only shrink: a package or module that
// is not listed fails the test, and so does a line the server no longer reaches, so
// a PR that removes an import deletes the matching lines in the same change.
//
// The numbers come from the same query a reader can run by hand from the root of a
// checkout (standard library, engine and the server itself are not counted). It is
// pinned to linux/amd64 without cgo: some dependencies (gopsutil and the packages
// it pulls in) bring different modules per platform, and the guard must give the
// same answer on a laptop and on CI.
//
//	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 GOWORK="$PWD/go.work" go list -deps \
//	  -f '{{if not .Standard}}{{.Module.Path}} {{.ImportPath}}{{end}}' \
//	  ./internal/adapter/server

const (
	serverClosurePackage = "github.com/stacklok/mecatl/internal/adapter/server"
	serverClosureRoot    = "github.com/stacklok/mecatl"
	serverClosureEngine  = "github.com/stacklok/mecatl/engine"
	serverClosureFile    = "testdata/server_closure.txt"
)

// closure entry kinds.
const (
	kindRepo     = "repo"     // a package of the root module, by path relative to its root
	kindContract = "contract" // a package under contracts/ of the root module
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
// allowlist entry. ok is false for the server itself and for engine packages: the
// engine module is bounded by its own layering test.
func classifyClosurePackage(modulePath, importPath string) (e closureEntry, ok bool) {
	switch modulePath {
	case serverClosureEngine:
		return closureEntry{}, false
	case serverClosureRoot:
		if importPath == serverClosurePackage {
			return closureEntry{}, false
		}
		rel := strings.TrimPrefix(importPath, serverClosureRoot+"/")
		if strings.HasPrefix(rel, "contracts/") {
			return closureEntry{kind: kindContract, name: rel}, true
		}
		return closureEntry{kind: kindRepo, name: rel}, true
	default:
		return closureEntry{kind: kindModule, name: modulePath}, true
	}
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
		"-f", "{{if not .Standard}}{{.Module.Path}} {{.ImportPath}}{{end}}",
		"./internal/adapter/server")
	cmd.Env = append(cmd.Env, "GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps ./internal/adapter/server: %v\n%s", err, stderr.String())
	}
	seen := make(map[string]bool)
	var reached []closureEntry
	for line := range strings.SplitSeq(string(output), "\n") {
		modulePath, importPath, found := strings.Cut(strings.TrimSpace(line), " ")
		if !found {
			continue
		}
		e, ok := classifyClosurePackage(modulePath, importPath)
		if !ok || seen[e.key()] {
			continue
		}
		seen[e.key()] = true
		reached = append(reached, e)
	}
	return reached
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

	t.Logf("server closure: %d repo packages, %d contract packages, %d third-party modules",
		countKind(reached, kindRepo), countKind(reached, kindContract), countKind(reached, kindModule))

	if mayPruneClosure(updateBaselines(), added, stale) {
		if err := os.WriteFile(path, dropClosureLines(data, stale), 0o644); err != nil {
			t.Fatalf("write %s: %v", serverClosureFile, err)
		}
		t.Logf("removed %d stale lines from %s", len(stale), serverClosureFile)
		return
	}

	for _, problem := range closureProblems(added, stale) {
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
		{serverClosureRoot, serverClosurePackage, closureEntry{}, false},
		{serverClosureEngine, serverClosureEngine + "/port", closureEntry{}, false},
		{serverClosureRoot, serverClosureRoot + "/internal/adapter/skills", closureEntry{kind: kindRepo, name: "internal/adapter/skills"}, true},
		{serverClosureRoot, serverClosureRoot + "/mcp/oauthlogin", closureEntry{kind: kindRepo, name: "mcp/oauthlogin"}, true},
		{serverClosureRoot, serverClosureRoot + "/contracts/sessionaffinity", closureEntry{kind: kindContract, name: "contracts/sessionaffinity"}, true},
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
