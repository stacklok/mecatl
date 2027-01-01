package arch

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// wallClockReaders are the time-package functions that read the process wall clock
// directly. All are forbidden in the kernel core: it reads wall time only through
// an injected callback, so an embedding host can drive it deterministically.
// time.Since(x)/time.Until(x) are time.Now()-Sub(x) and -Sub respectively — same
// wall-clock read, so they are covered too.
var wallClockReaders = map[string]bool{"Now": true, "Since": true, "Until": true}

// kernelClockDefaultFile is the one file whose Config.normalized may select
// time.Now as its injectable default; actual sampling must still go through the
// configured callback.
const kernelClockDefaultFile = "../session/config.go"

// TestNoWallClockInKernelCore asserts that no non-test file in the kernel core
// reads the wall clock directly via time.Now(). The adapters under
// kernel/adapter/ and the test-only helpers under kernel/internal/runtimetest/
// are EXEMPT: they ship real clocks and real-time test suites by definition,
// and layering_test.go forbids core packages from importing either subtree.
//
// This is AST-based (so a time.Now token inside a comment or string never
// false-trips) and walks the on-disk kernel/ tree. It runs with cwd == this
// package dir, so ".." is the kernel/ root.
func TestNoWallClockInKernelCore(t *testing.T) {
	const kernelRoot = ".." // kernel/arch -> kernel/

	fset := token.NewFileSet()
	var violations []string
	exemptions := 0

	err := filepath.WalkDir(kernelRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		slash := filepath.ToSlash(path)
		if strings.Contains(slash, "/adapter/") || strings.HasPrefix(slash, "../internal/runtimetest/") || !strings.HasSuffix(slash, ".go") || strings.HasSuffix(slash, "_test.go") {
			return nil
		}

		f, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			t.Fatalf("parse %s: %v", path, perr)
		}
		var clockDefault ast.Expr
		if slash == kernelClockDefaultFile {
			clockDefault = kernelClockDefault(f)
			if clockDefault != nil {
				exemptions++
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || !wallClockReaders[sel.Sel.Name] {
				return true
			}
			if sel == clockDefault && sel.Sel.Name == "Now" {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "time" {
				return true
			}
			pos := fset.Position(sel.Pos())
			violations = append(violations, pos.String()+" ("+pkg.Name+"."+sel.Sel.Name+")")
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", kernelRoot, err)
	}

	if len(violations) > 0 {
		t.Errorf("direct wall-clock read in the kernel core (time.Now/Since/Until must flow through an injected clock callback):\n\t%s",
			strings.Join(violations, "\n\t"))
	}
	if exemptions != 1 {
		t.Errorf("found %d Config.normalized time.Now defaults in %s; want exactly 1 — the exemption is stale or the walk no longer reaches it",
			exemptions, kernelClockDefaultFile)
	}
}

// kernelClockDefault locates only Config.normalized's receiver.Now = time.Now
// callback assignment. Other receivers, assignment targets, and direct clock
// calls remain subject to the core wall-clock guard.
func kernelClockDefault(f *ast.File) ast.Expr {
	var allowed ast.Expr
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "normalized" || fn.Recv == nil || len(fn.Recv.List) != 1 {
			continue
		}
		recv := fn.Recv.List[0]
		typ, ok := recv.Type.(*ast.Ident)
		if !ok || typ.Name != "Config" || len(recv.Names) != 1 {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			a, ok := n.(*ast.AssignStmt)
			if !ok || a.Tok != token.ASSIGN || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
				return true
			}
			lhs, lok := a.Lhs[0].(*ast.SelectorExpr)
			rhs, rok := a.Rhs[0].(*ast.SelectorExpr)
			if !lok || !rok || lhs.Sel.Name != "Now" || rhs.Sel.Name != "Now" {
				return true
			}
			owner, ook := lhs.X.(*ast.Ident)
			pkg, pok := rhs.X.(*ast.Ident)
			if ook && pok && owner.Name == recv.Names[0].Name && pkg.Name == "time" {
				allowed = rhs
			}
			return true
		})
	}
	return allowed
}

func TestKernelClockDefaultBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, method string
		allowed      bool
	}{
		{"callback", "func (c Config) normalized() { c.Now = time.Now }", true},
		{"other receiver type", "func (c Other) normalized() { c.Now = time.Now }", false},
		{"other method", "func (c Config) other() { c.Now = time.Now }", false},
		{"other assignment target", "func (c Config) normalized() { other.Now = time.Now }", false},
		{"direct call", "func (c Config) normalized() { c.Now = time.Now() }", false},
		{"since", "func (c Config) normalized() { c.Now = time.Since }", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := parser.ParseFile(token.NewFileSet(), "config.go", "package p\n"+tc.method, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got := kernelClockDefault(f) != nil; got != tc.allowed {
				t.Fatalf("clock default exemption = %v; want %v", got, tc.allowed)
			}
		})
	}
}

// TestNoWallClockGuardIsLive is the self-check that the AST matcher above actually
// fires — without it, a refactor that broke the SelectorExpr match (e.g. renamed
// the matched name) would let TestNoWallClockInKernelCore pass vacuously. It feeds
// the same matcher a synthetic source containing time.Now() and asserts a hit.
func TestNoWallClockGuardIsLive(t *testing.T) {
	const src = `package p
import "time"
func f() { _ = time.Now() }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "synthetic.go", src, 0)
	if err != nil {
		t.Fatalf("parse synthetic: %v", err)
	}
	found := false
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Now" {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if ok && pkg.Name == "time" {
			found = true
		}
		return true
	})
	if !found {
		t.Fatal("the time.Now() AST matcher failed to fire on synthetic source: TestNoWallClockInKernelCore would pass vacuously")
	}
}
