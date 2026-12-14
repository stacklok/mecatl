package identitybroker_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/identitybroker"
	"github.com/stacklok/mecatl/identitybroker/contract"
)

// notAliased are the exported names of the contract that this package
// deliberately does not repeat. IsToken is the rule the broker applies to its own
// configuration; the root keeps an unexported wrapper so its exported API does not
// grow.
var notAliased = []string{"IsToken"}

// topLevelDecls returns the top-level declarations of the non-test files of dir
// by name, functions without a receiver included, each with its syntax.
func topLevelDecls(t *testing.T, dir string) map[string][]ast.Node {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	decls := make(map[string][]ast.Node)
	fset := token.NewFileSet()
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		for _, decl := range parsed.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil {
					decls[d.Name.Name] = append(decls[d.Name.Name], d)
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						decls[s.Name.Name] = append(decls[s.Name.Name], s)
					case *ast.ValueSpec:
						for _, name := range s.Names {
							decls[name.Name] = append(decls[name.Name], s)
						}
					}
				}
			}
		}
	}
	return decls
}

// mentionsContract reports whether node refers to contract.name.
func mentionsContract(node ast.Node, name string) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == name {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "contract" {
				found = true
			}
		}
		return !found
	})
	return found
}

// TestEveryContractNameHasAnAlias fails when an exported top-level name of the
// contract has no alias, constant, or forwarding function in this package. The
// importers of identitybroker other than the server and agentcredential rely on
// those names resolving here.
func TestEveryContractNameHasAnAlias(t *testing.T) {
	exported := topLevelDecls(t, "contract")
	aliases := topLevelDecls(t, ".")
	for name := range exported {
		if !ast.IsExported(name) || slices.Contains(notAliased, name) {
			continue
		}
		if !slices.ContainsFunc(aliases[name], func(n ast.Node) bool { return mentionsContract(n, name) }) {
			t.Errorf("contract.%s has no alias in package identitybroker: declare %s = contract.%s (or a forwarding function) in contract_aliases.go", name, name, name)
		}
	}
	for _, name := range notAliased {
		if _, ok := exported[name]; !ok {
			t.Errorf("notAliased lists %s, which the contract no longer exports", name)
		}
	}
}

// TestContractTypesAreTheSameTypes pins that the aliases are aliases, not new
// types: a value built through either name satisfies the other, so errors.As,
// type switches and interface assertions keep working across the two imports.
func TestContractTypesAreTheSameTypes(t *testing.T) {
	for name, pair := range map[string][2]reflect.Type{
		"Error":   {reflect.TypeFor[identitybroker.Error](), reflect.TypeFor[contract.Error]()},
		"Token":   {reflect.TypeFor[identitybroker.Token](), reflect.TypeFor[contract.Token]()},
		"Service": {reflect.TypeFor[identitybroker.Service](), reflect.TypeFor[contract.Service]()},
	} {
		if pair[0] != pair[1] {
			t.Errorf("identitybroker.%s is %v, want the type of contract.%s", name, pair[0], name)
		}
	}
}
