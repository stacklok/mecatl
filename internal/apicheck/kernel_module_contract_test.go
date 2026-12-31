package apicheck

import (
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The kernel module (kernel/, github.com/stacklok/mecatl/kernel) is the bottom of
// the repository's module graph: it requires no other mecatl module, and no other
// workspace module requires it yet, so it can be published and versioned on its
// own. Workspace mode hides both directions (every sibling resolves from the
// checkout without a require line), so these guards read go.mod files and resolve
// the module with GOWORK=off. They shell out to the go tool rather than import
// kernel packages, so the root module does not depend on the kernel either.

const kernelModule = mecatlModulePrefix + "/kernel"

// otherMecatlModule reports whether path names a module of this repository other
// than the kernel module.
func otherMecatlModule(path string) bool {
	return path != kernelModule && (path == mecatlModulePrefix || strings.HasPrefix(path, mecatlModulePrefix+"/"))
}

// kernelGoModViolations returns why mod breaks the kernel go.mod contract: a
// requirement on any other mecatl module, or any replace directive.
func kernelGoModViolations(mod goModFile) []string {
	var found []string
	for _, path := range mecatlRequirements(mod) {
		if path != kernelModule {
			found = append(found, "require "+path)
		}
	}
	for _, replace := range mod.Replace {
		found = append(found, "replace "+replace.Old.Path)
	}
	return found
}

// TestKernelModuleRequiresNoMecatlModule is invariant 1: kernel/go.mod requires
// no other mecatl module and holds no replace directive, so a consumer resolves
// it from its published version alone.
func TestKernelModuleRequiresNoMecatlModule(t *testing.T) {
	repo := repoRoot(t)
	mod := readGoMod(t, repo, filepath.Join(repo, "kernel", "go.mod"))
	if mod.Module.Path != kernelModule {
		t.Fatalf("kernel/go.mod declares module %q, want %q", mod.Module.Path, kernelModule)
	}
	if found := kernelGoModViolations(mod); len(found) > 0 {
		t.Fatalf("kernel/go.mod has %v; the kernel module must require no other %s module and use no replace directive", found, mecatlModulePrefix)
	}
}

// TestKernelModuleResolvesWithoutTheWorkspace is invariant 2: with GOWORK=off the
// kernel module resolves only what its go.mod declares, so neither its package
// closure, tests included, nor its module graph may hold another mecatl module.
func TestKernelModuleResolvesWithoutTheWorkspace(t *testing.T) {
	repo := repoRoot(t)
	dir := filepath.Join(repo, "kernel")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=readonly")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("GOWORK=off go %s in kernel/: %v\n%s", strings.Join(args, " "), err, output)
		}
		return string(output)
	}
	packages := 0
	for line := range strings.SplitSeq(run("list", "-deps", "-test", "-f", "{{with .Module}}{{.Path}}{{end}}\t{{.Dir}}", "./..."), "\n") {
		modulePath, pkgDir, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if otherMecatlModule(modulePath) {
			t.Fatalf("kernel/ reaches the module %s without the workspace; the kernel module must reach no other %s module", modulePath, mecatlModulePrefix)
		}
		if modulePath == kernelModule {
			// Read the module's sources so a cached PASS does not outlive an edit
			// of its imports (see readSources).
			packages++
			readSources(t, pkgDir)
		}
	}
	if packages == 0 {
		t.Fatalf("go list -deps -test ./... in kernel/ listed no package of %s; the guard would pass vacuously", kernelModule)
	}
	for line := range strings.SplitSeq(run("list", "-m", "all"), "\n") {
		path, _, _ := strings.Cut(line, " ")
		if otherMecatlModule(path) {
			t.Fatalf("the kernel module graph holds %s; it must hold no other %s module", path, mecatlModulePrefix)
		}
	}
}

// isKernelImport reports whether path is the kernel module or one of its packages.
func isKernelImport(path string) bool {
	return path == kernelModule || strings.HasPrefix(path, kernelModule+"/")
}

// findKernelImportsInModuleDir parses imports of every .go file owned by the
// module at dir — including build-constrained and cross-OS files that plain
// `go list` omits — stopping at nested module boundaries (directories with
// their own go.mod) and standard ignored directories.
func findKernelImportsInModuleDir(dir string) ([]string, int, error) {
	fset := token.NewFileSet()
	var violations []string
	files := 0
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if path == dir {
				return nil
			}
			name := d.Name()
			if name == "testdata" || name == "vendor" || name == "node_modules" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		files++
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return fmt.Errorf("parse imports in %s: %w", path, err)
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			rel = path
		}
		for _, imp := range file.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return fmt.Errorf("unquote import in %s: %w", path, err)
			}
			if isKernelImport(importPath) {
				violations = append(violations, filepath.ToSlash(rel)+": "+importPath)
			}
		}
		return nil
	})
	return violations, files, err
}

// workspaceNonKernelModules parses go.work and returns the disk paths of every
// workspace module besides kernel, asserting that ./kernel and at least one
// other module are present so callers cannot pass vacuously.
func workspaceNonKernelModules(t *testing.T, repo string) []string {
	t.Helper()
	workPath := filepath.Join(repo, "go.work")
	data, err := os.ReadFile(workPath)
	if err != nil {
		t.Fatalf("read %s: %v", workPath, err)
	}
	uses, err := goWorkUses(string(data))
	if err != nil {
		t.Fatalf("parse %s: %v", workPath, err)
	}
	kernelDir := filepath.Join(repo, "kernel")
	var others []string
	sawKernel := false
	for _, usePath := range uses {
		if filepath.Join(repo, usePath) == kernelDir {
			sawKernel = true
			continue
		}
		others = append(others, usePath)
	}
	if !sawKernel {
		t.Fatalf("go.work does not use ./kernel; the kernel module must be a workspace module")
	}
	if len(others) == 0 {
		t.Fatal("go.work lists no module besides kernel; the guard would pass vacuously")
	}
	return others
}

// TestNoWorkspaceModuleRequiresKernel is invariant 3: no other module of the
// checkout workspace requires the kernel module, so nothing consumes it before it
// is published.
func TestNoWorkspaceModuleRequiresKernel(t *testing.T) {
	repo := repoRoot(t)
	for _, diskPath := range workspaceNonKernelModules(t, repo) {
		dir := filepath.Join(repo, diskPath)
		mod := readGoMod(t, repo, filepath.Join(dir, "go.mod"))
		if slices.Contains(mecatlRequirements(mod), kernelModule) {
			t.Errorf("%s/go.mod (%s) requires %s; no other workspace module may require the kernel module", diskPath, mod.Module.Path, kernelModule)
		}
	}
}

// TestNoWorkspaceModuleImportsKernel is the workspace-mode half of invariant 3:
// even without a go.mod require line, go.work would resolve an import of
// github.com/stacklok/mecatl/kernel from another workspace module (and
// depguard's !**/kernel/**.go exclusion cannot distinguish a nested directory
// named kernel inside another module). Inspect every non-kernel workspace
// module's package closure under go.work (tests included) and also AST-scan all
// module-owned .go files so build-constrained or cross-OS files cannot bypass
// the guard.
func TestNoWorkspaceModuleImportsKernel(t *testing.T) {
	repo := repoRoot(t)
	for _, diskPath := range workspaceNonKernelModules(t, repo) {
		dir := filepath.Join(repo, diskPath)
		mod := readGoMod(t, repo, filepath.Join(dir, "go.mod"))
		cmd := checkoutGoCommand(repo, dir, "list", "-mod=readonly", "-deps", "-test", "-f", "{{with .Module}}{{.Path}}{{end}}\t{{.ImportPath}}\t{{.Dir}}", "./...")
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list -deps -test ./... in %s: %v\n%s", diskPath, err, output)
		}
		packages := 0
		for line := range strings.SplitSeq(string(output), "\n") {
			modulePath, rest, ok := strings.Cut(line, "\t")
			if !ok {
				continue
			}
			importPath, pkgDir, ok := strings.Cut(rest, "\t")
			if !ok {
				continue
			}
			if modulePath == kernelModule || isKernelImport(importPath) {
				t.Errorf("%s (%s) reaches %s under go.work; no other workspace module may import %s", diskPath, mod.Module.Path, importPath, kernelModule)
			}
			if modulePath == mod.Module.Path && pkgDir != "" {
				packages++
				readSources(t, pkgDir)
			}
		}
		if packages == 0 {
			t.Fatalf("go list -deps -test ./... in %s listed no package of %s; the guard would pass vacuously", diskPath, mod.Module.Path)
		}
		violations, files, err := findKernelImportsInModuleDir(dir)
		if err != nil {
			t.Fatalf("scan imports in %s: %v", diskPath, err)
		}
		if files == 0 {
			t.Fatalf("import scan in %s visited no .go files; the guard would pass vacuously", diskPath)
		}
		for _, v := range violations {
			t.Errorf("%s (%s) imports kernel in %s; no other workspace module may import %s", diskPath, mod.Module.Path, v, kernelModule)
		}
	}
}

// TestKernelModuleGuardsRejectOtherModules is the negative control of the tests
// above: a requirement on another mecatl module, in single-line or block form, and
// any replace directive are rejected; build-constrained and cross-OS imports of
// the kernel module are rejected while nested modules and lookalike paths are
// spared. otherMecatlModule spares only the kernel module itself.
func TestKernelModuleGuardsRejectOtherModules(t *testing.T) {
	repo := repoRoot(t)
	engineModule := mecatlModulePrefix + "/engine"
	for _, tt := range []struct {
		name, body string
		want       []string
	}{
		{"engine", "require " + engineModule + " v0.20.0\n", []string{"require " + engineModule}},
		{"root in a block", "require (\n\t" + mecatlModulePrefix + " v0.0.52\n\tgoogle.golang.org/grpc v1.85.0\n)\n", []string{"require " + mecatlModulePrefix}},
		{"third-party replace", "replace google.golang.org/grpc => ../grpc\n", []string{"replace google.golang.org/grpc"}},
		{"third party only", "require google.golang.org/grpc v1.85.0\n", nil},
		{"lookalike prefix", "require " + mecatlModulePrefix + "x/other v0.1.0\n", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "go.mod")
			if err := os.WriteFile(path, []byte("module "+kernelModule+"\n\ngo 1.27\n\n"+tt.body), 0o600); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
			if got := kernelGoModViolations(readGoMod(t, repo, path)); !slices.Equal(got, tt.want) {
				t.Fatalf("kernelGoModViolations = %v, want %v", got, tt.want)
			}
		})
	}
	for path, want := range map[string]bool{
		kernelModule:                     false,
		mecatlModulePrefix:               true,
		engineModule:                     true,
		mecatlModulePrefix + "/adapters": true,
		mecatlModulePrefix + "x":         false,
		"google.golang.org/grpc":         false,
		"":                               false,
	} {
		if got := otherMecatlModule(path); got != want {
			t.Errorf("otherMecatlModule(%q) = %v, want %v", path, got, want)
		}
	}
	for path, want := range map[string]bool{
		kernelModule:             true,
		kernelModule + "/codec":  true,
		kernelModule + "x/codec": false,
		engineModule + "/kernel": false,
		"google.golang.org/grpc": false,
		"":                       false,
	} {
		if got := isKernelImport(path); got != want {
			t.Errorf("isKernelImport(%q) = %v, want %v", path, got, want)
		}
	}
	t.Run("build-constrained imports", func(t *testing.T) {
		root := t.TempDir()
		write := func(rel, content string) {
			t.Helper()
			full := filepath.Join(root, rel)
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", full, err)
			}
			if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
				t.Fatalf("write %s: %v", full, err)
			}
		}
		write("go.mod", "module fixture.invalid/other\n\ngo 1.27\n")
		write("clean.go", "package other\n\nimport _ \""+kernelModule+"x/lookalike\"\n")
		write("sub/tag_dev.go", "//go:build microvm_dev\n\npackage sub\n\nimport _ \""+kernelModule+"/codec\"\n")
		write("sub/win_only.go", "//go:build windows\n\npackage sub\n\nimport _ \""+kernelModule+"\"\n")
		// Nested module has its own go.mod and must not be scanned as part of root.
		write("kernel/go.mod", "module "+kernelModule+"\n\ngo 1.27\n")
		write("kernel/self.go", "package self\n\nimport _ \""+kernelModule+"/codec\"\n")

		got, files, err := findKernelImportsInModuleDir(root)
		if err != nil {
			t.Fatalf("findKernelImportsInModuleDir: %v", err)
		}
		if files != 3 {
			t.Fatalf("visited %d files, want 3", files)
		}
		want := []string{
			"sub/tag_dev.go: " + kernelModule + "/codec",
			"sub/win_only.go: " + kernelModule,
		}
		if !slices.Equal(got, want) {
			t.Fatalf("violations = %v, want %v", got, want)
		}
	})
}
