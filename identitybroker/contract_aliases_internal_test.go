package identitybroker

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/identitybroker/contract"
)

// unaliasedContractNames are the contract's exported names that deliberately
// have no declaration here. IsToken was the broker's unexported isToken before
// the move; the contract exports it only because its rule now lives in another
// package, so aliasing it would add a name the broker never exported.
var unaliasedContractNames = map[string]bool{"IsToken": true}

// TestEveryContractNameResolvesInTheBroker keeps contract_aliases.go complete:
// a name the contract gains without an alias here would break callers that
// still spell it identitybroker.X.
func TestEveryContractNameResolvesInTheBroker(t *testing.T) {
	t.Parallel()

	want := exportedDecls(t, "contract")
	have := exportedDecls(t, ".")
	if len(want) == 0 {
		t.Fatal("found no exported declarations in package contract")
	}
	for name, kind := range want {
		if unaliasedContractNames[name] {
			if _, ok := have[name]; ok {
				t.Errorf("contract.%s is listed as unaliased but package identitybroker declares it", name)
			}
			continue
		}
		got, ok := have[name]
		switch {
		case !ok:
			t.Errorf("contract %s %s has no declaration in package identitybroker; add one to contract_aliases.go", kind, name)
		case got != kind:
			t.Errorf("contract.%s is a %s, but package identitybroker declares it as a %s", name, kind, got)
		}
	}
	for name := range unaliasedContractNames {
		if _, ok := want[name]; !ok {
			t.Errorf("unaliased name %s is no longer exported by package contract; drop it from the list", name)
		}
	}
}

func TestContractAliasesAreTheContractTypes(t *testing.T) {
	t.Parallel()

	for _, pair := range []struct{ broker, contract reflect.Type }{
		{reflect.TypeFor[Error](), reflect.TypeFor[contract.Error]()},
		{reflect.TypeFor[Token](), reflect.TypeFor[contract.Token]()},
		{reflect.TypeFor[Service](), reflect.TypeFor[contract.Service]()},
		{reflect.TypeFor[Ceiling](), reflect.TypeFor[contract.Ceiling]()},
		{reflect.TypeFor[Code](), reflect.TypeFor[contract.Code]()},
		{reflect.TypeFor[Reason](), reflect.TypeFor[contract.Reason]()},
	} {
		if pair.broker != pair.contract {
			t.Errorf("identitybroker type %v is not contract type %v", pair.broker, pair.contract)
		}
	}
}

// exportedDecls returns the kind ("type", "const", "var" or "func") of every
// exported top-level declaration in dir's non-test Go files. Methods are not
// top-level names, so they are skipped.
func exportedDecls(t *testing.T, dir string) map[string]string {
	t.Helper()

	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	decls := make(map[string]string)
	fset := token.NewFileSet()
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.IsExported() {
					decls[d.Name.Name] = "func"
				}
			case *ast.GenDecl:
				kind := d.Tok.String()
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							decls[s.Name.Name] = kind
						}
					case *ast.ValueSpec:
						for _, name := range s.Names {
							if name.IsExported() {
								decls[name.Name] = kind
							}
						}
					}
				}
			}
		}
	}
	return decls
}
