package dtogen

import (
	"context"
	"fmt"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func writeFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// loadOne loads and diagnoses the single package in cfg.Dir.
func loadOne(cfg *packages.Config) (*packages.Package, error) {
	pkgs, err := packages.Load(cfg, ".")
	if err != nil {
		return nil, err
	}
	if err := loadDiagnostics(pkgs); err != nil {
		return nil, err
	}
	if len(pkgs) != 1 {
		return nil, fmt.Errorf("expected one declaring package, got %d", len(pkgs))
	}
	return pkgs[0], nil
}

// isolatedTestEnv returns os.Environ() with the go command's ambient
// configuration replaced by a hermetic, offline one, then extra applied last.
// It never mutates the process environment, so callers may run in parallel.
// Only tests that deliberately probe ambient inheritance use t.Setenv, and
// they stay nonparallel.
func isolatedTestEnv(extra ...string) []string {
	return withEnv(withEnv(os.Environ(), isolatedGoSettings...), extra...)
}

var isolatedGoSettings = []string{
	"GOWORK=off", "GOENV=off", "GOFLAGS=-mod=readonly",
	"GOPACKAGESDRIVER=off", "GOTOOLCHAIN=local", "GOPROXY=off",
}

// withEnv returns a fresh copy of base with every key named in extra replaced
// by extra's KEY=value entries, appended in order.
func withEnv(base []string, extra ...string) []string {
	keys := make(map[string]bool, len(extra))
	for _, entry := range extra {
		key, _, _ := strings.Cut(entry, "=")
		keys[key] = true
	}
	env := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		if key, _, _ := strings.Cut(entry, "="); !keys[key] {
			env = append(env, entry)
		}
	}
	return append(env, extra...)
}

func moduleFixture(t *testing.T, source string) LoadConfig {
	t.Helper()
	parent := t.TempDir()
	// A nested module must win over its enclosing parent module. No require or
	// replace directive is needed.
	writeFixture(t, filepath.Join(parent, "go.mod"), "module example.invalid/parent\n\ngo 1.27.3\n")
	module := filepath.Join(parent, "kernel")
	writeFixture(t, filepath.Join(module, "go.mod"), "module github.com/stacklok/mecatl/kernel\n\ngo 1.27.3\n")
	writeFixture(t, filepath.Join(module, "codec/limits.go"), "package codec\ntype Limits struct { MaxBytes int }\ntype Budget struct{}\ntype Reader struct{}\n")
	dir := filepath.Join(module, "owner")
	writeFixture(t, filepath.Join(dir, "owner.go"), "package owner\n"+source)
	return LoadConfig{Dir: dir, Types: []string{"Record"}, Output: "zz_cbor_generated.go", Emit: "cbor,clone,equal", Env: isolatedTestEnv()}
}

const callers = `
import "github.com/stacklok/mecatl/kernel/codec"
type Record struct { Value string ` + "`cbor:\"value\"`" + ` }
func init() { panic("dtogen executed an owner initialization trap") }
func handwritten(v Record, b *codec.Budget, r *codec.Reader) (Record, error) {
 if err := v.CheckCBOR(b, 0, 100); err != nil { return Record{}, err }
 _ = v.Clone().AppendCBOR(nil)
 var other Record
 err := other.ReadCBOR(r, 0, 100)
 if !other.Equal(v) { return Record{}, err }
 return other, err
}
var _ func(Record, *codec.Budget, int, int) error = Record.CheckCBOR
var _ func(Record, []byte) []byte = Record.AppendCBOR
var _ func(*Record, *codec.Reader, int, int) error = (*Record).ReadCBOR
var _ func(Record) Record = Record.Clone
var _ func(Record, Record) bool = Record.Equal
`

func TestLoadRegenerationSeam(t *testing.T) {
	t.Parallel()
	for name, prior := range map[string]string{
		"missing":       "",
		"broken syntax": GeneratedMarker + "\nthis is not Go; import (",
		"broken types":  GeneratedMarker + "\npackage owner\nvar broken MissingType\n",
		"stale signatures": GeneratedMarker + `
package owner
func CheckRecord() {}
func (v Record) Clone() int { return 0 }
func (v Record) Equal() {}
`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			config := moduleFixture(t, callers)
			config.Types = []string{"Record", "Record"}
			out := filepath.Join(config.Dir, config.Output)
			if prior != "" {
				writeFixture(t, out, prior)
			}
			loaded, err := Load(context.Background(), config)
			if err != nil {
				t.Fatal(err)
			}
			if len(loaded.Roots) != 1 || loaded.Roots[0].Obj().Name() != "Record" {
				t.Fatalf("roots: %v", loaded.Roots)
			}
			if loaded.Package.Module.Dir != filepath.Dir(config.Dir) {
				t.Fatalf("wrong containing module: %v", loaded.Package.Module)
			}
			if loaded.Package.Types.Path() != "github.com/stacklok/mecatl/kernel/owner" || loaded.Output != out {
				t.Fatalf("wrong loaded package/output: %s / %s", loaded.Package.Types.Path(), loaded.Output)
			}
			for _, method := range []string{"Clone", "Equal"} {
				if types.NewMethodSet(loaded.Roots[0]).Lookup(loaded.Package.Types, method) == nil {
					t.Fatalf("missing method %s", method)
				}
			}
			data, err := os.ReadFile(out)
			if prior == "" {
				if !os.IsNotExist(err) {
					t.Fatalf("load created output: %q, %v", data, err)
				}
			} else if err != nil || string(data) != prior {
				t.Fatalf("load changed prior output: %q, %v", data, err)
			}
			// Stand in for the later emitter only in this disposable module. A
			// normal load, with NO overlay, must accept the replacement and all
			// handwritten function and method callers. These are not codec bodies.
			writeFixture(t, out, GeneratedMarker+`
package owner
import "github.com/stacklok/mecatl/kernel/codec"
func (v Record) CheckCBOR(*codec.Budget, int, int) error { return nil }
func (v Record) AppendCBOR(dst []byte) []byte { return dst }
func (v *Record) ReadCBOR(*codec.Reader, int, int) error { return nil }
func (v Record) Clone() Record { return v }
func (v Record) Equal(other Record) bool { return v == other }
`)
			if _, err := loadOne(&packages.Config{
				Dir: config.Dir, Env: loadEnvironment(config.Env), BuildFlags: []string{"-mod=readonly"},
				Mode: packages.NeedName | packages.NeedTypes | packages.NeedImports | packages.NeedDeps,
			}); err != nil {
				t.Fatalf("replacement without overlay: %v", err)
			}
		})
	}
}

func TestLoadDoesNotHideHandwrittenErrors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, extra, reason string }{
		{"unrelated function", "func broken() { var n int = \"bad\"; _ = n }", "cannot use"},
		{"schema field", "", "MissingSchemaType"},
		{"method caller", "var _ string = Record{}.Clone()", "cannot use"},
		{"function caller", "var _ = Record{}.CheckCBOR(nil)", "not enough arguments"},
		{"old root caller", "var _ = CheckRemoved", "undefined: CheckRemoved"},
		{"syntax", "func broken( {", "expected"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			source := callers + "\n" + test.extra
			if test.name == "schema field" {
				source = strings.Replace(source, "Value string", "Value MissingSchemaType", 1)
			}
			config := moduleFixture(t, source)
			prior := GeneratedMarker + "\nnot valid Go"
			out := filepath.Join(config.Dir, config.Output)
			writeFixture(t, out, prior)
			if _, err := Load(context.Background(), config); err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("got %v; want handwritten diagnostic %q", err, test.reason)
			}
			data, err := os.ReadFile(out)
			if err != nil || string(data) != prior {
				t.Fatalf("failure changed prior output: %q, %v", data, err)
			}
		})
	}
}

func TestLoadRootGuardsAndCollisions(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, source, reason string }{
		{"missing", "type Other struct{}", "not a locally declared type"},
		{"variable", "var Record int", "not a locally declared type"},
		{"alias", "type Local struct{}; type Record = Local", "is an alias"},
		{"imported alias", "import \"net/url\"; type Record = url.URL", "is an alias"},
		{"generic", "type Record[T any] struct { Value T }", "is generic"},
		{"check", "type Record struct{}; func (Record) CheckCBOR() {}", "collides with generated CheckCBOR"},
		{"append", "type Record struct{}; func (Record) AppendCBOR() {}", "collides with generated AppendCBOR"},
		{"read", "type Record struct{}; func (*Record) ReadCBOR() {}", "collides with generated ReadCBOR"},
		{"clone", "type Record struct{}; func (Record) Clone() Record { return Record{} }", "collides with generated Clone"},
		{"pointer equal", "type Record struct{}; func (*Record) Equal(Record) bool { return true }", "collides with generated Equal"},
		{"field clone", "type Record struct { Clone string }", "field Clone collides"},
		{"field equal", "type Record struct { Equal bool }", "field Equal collides"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			config := moduleFixture(t, test.source)
			_, err := Load(context.Background(), config)
			if err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("got %v; want reason %q", err, test.reason)
			}
		})
	}
}

func TestLoadOnlyOverlaysOwnedOutput(t *testing.T) {
	t.Parallel()
	config := moduleFixture(t, callers)
	writeFixture(t, filepath.Join(config.Dir, "zz_other_generated.go"), GeneratedMarker+"\npackage owner\nvar unrelated MissingOtherType\n")
	_, err := Load(context.Background(), config)
	if err == nil || !strings.Contains(err.Error(), "MissingOtherType") {
		t.Fatalf("sibling generated-file diagnostic lost: %v", err)
	}
}

func TestLoadActiveFilesAndSortedRoots(t *testing.T) {
	t.Parallel()
	config := moduleFixture(t, callers+"\ntype Zulu struct{}\n")
	config.Types = []string{"Zulu", "Record", "Zulu"}
	writeFixture(t, filepath.Join(config.Dir, "aaa_ignored.go"), "//go:build ignore\n\npackage different\nnot valid Go\n")
	loaded, err := Load(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Roots) != 2 || loaded.Roots[0].Obj().Name() != "Record" || loaded.Roots[1].Obj().Name() != "Zulu" {
		t.Fatalf("unsorted roots: %v", loaded.Roots)
	}
}

func TestLoadDependencyErrors(t *testing.T) {
	t.Parallel()
	config := moduleFixture(t, "import \"github.com/stacklok/mecatl/kernel/broken\"\ntype Record struct { Value broken.Value }")
	writeFixture(t, filepath.Join(filepath.Dir(config.Dir), "broken/value.go"), "package broken\ntype Value MissingDependencyType\n")
	_, err := Load(context.Background(), config)
	if err == nil || !strings.Contains(err.Error(), "MissingDependencyType") {
		t.Fatalf("dependency diagnostic lost: %v", err)
	}
}

func TestLoadOutputProtection(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ output, reason string }{
		{"../outside.go", "package-local"}, {"/outside.go", "package-local"},
		{"", "package-local"}, {"output.txt", "package-local"},
		{"output_test.go", "package-local"}, {"_output.go", "package-local"}, {".output.go", "package-local"},
	} {
		t.Run(test.output, func(t *testing.T) {
			t.Parallel()
			config := moduleFixture(t, "type Record struct{}")
			config.Output = test.output
			if _, err := Load(context.Background(), config); err == nil || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("got %v; want %s", err, test.reason)
			}
		})
	}
	for _, kind := range []string{"unmarked", "symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			config := moduleFixture(t, "type Record struct{}")
			out := filepath.Join(config.Dir, config.Output)
			switch kind {
			case "unmarked":
				writeFixture(t, out, "package owner\n// handwritten\n")
			case "symlink":
				target := filepath.Join(t.TempDir(), "target.go")
				writeFixture(t, target, GeneratedMarker+"\npackage owner\n")
				if err := os.Symlink(target, out); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(out, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := Load(context.Background(), config); err == nil {
				t.Fatal("unsafe output accepted")
			}
		})
	}
}

// isolateAmbientGoEnvironment gives nonparallel tests that probe inheritance of
// the process environment a hermetic one, via t.Setenv.
func isolateAmbientGoEnvironment(t *testing.T) {
	t.Helper()
	for _, setting := range isolatedGoSettings {
		key, value, _ := strings.Cut(setting, "=")
		t.Setenv(key, value)
	}
}

// ambientModuleFixture is moduleFixture with LoadConfig.Env nil, so Load reads
// the process environment.
func ambientModuleFixture(t *testing.T, source string) LoadConfig {
	t.Helper()
	isolateAmbientGoEnvironment(t)
	config := moduleFixture(t, source)
	config.Env = nil
	return config
}

func TestLoadBuildContext(t *testing.T) {
	config := ambientModuleFixture(t, callers)
	poison := filepath.Join(t.TempDir(), "poison")
	writeFixture(t, poison, "not valid Go configuration")
	t.Setenv("GOWORK", poison) // Only the containing-module choice overrides ambient context.
	t.Setenv("GOFLAGS", "-mod=readonly -tags=codecfixture")
	writeFixture(t, filepath.Join(config.Dir, "owner.go"), "//go:build codecfixture\n\npackage owner\n"+callers)
	writeFixture(t, filepath.Join(config.Dir, "aaa_inactive.go"), "//go:build !codecfixture\n\npackage inactive\nnot valid Go\n")
	writeFixture(t, filepath.Join(config.Dir, "tagged.go"), "//go:build codecfixture\n\npackage owner\ntype Tagged struct {}\n")
	config.Types = append(config.Types, "Tagged")
	if _, err := Load(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOFLAGS", "-definitely-invalid-go-flag")
	if _, err := Load(context.Background(), config); err == nil || !strings.Contains(err.Error(), "definitely-invalid-go-flag") {
		t.Fatalf("build flag diagnostic hidden: %v", err)
	}
}

// TestGenerateRepositoryInheritsAmbientEnvironment keeps the exported entry
// point, which takes no environment, covered. Nonparallel because of t.Setenv.
func TestGenerateRepositoryInheritsAmbientEnvironment(t *testing.T) {
	isolateAmbientGoEnvironment(t)
	config := executableFixture(t, callers)
	writeFixture(t, filepath.Join(config.Dir, "registry.go"), "//go:generate go -C ../.. run "+generatorCommand+" -dir kernel/owner -types Record -emit cbor,clone,equal -out "+config.Output+"\npackage owner\n")
	root := filepath.Dir(filepath.Dir(config.Dir))
	ctx := context.Background()
	if err := GenerateRepository(ctx, root, true); err == nil || !strings.Contains(err.Error(), "missing data output") {
		t.Fatalf("check without output: %v", err)
	}
	if err := GenerateRepository(ctx, root, false); err != nil {
		t.Fatal(err)
	}
	if err := GenerateRepository(ctx, root, true); err != nil {
		t.Fatalf("check after generation: %v", err)
	}
}

func TestLoadEnvironmentPreservesChecksumPolicy(t *testing.T) {
	for _, value := range []string{"sum.golang.org", "sum.golang.org https://sum.golang.org"} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("GOSUMDB", value)
			if !slices.Contains(loadEnvironment(nil), "GOSUMDB="+value) {
				t.Fatal("loader replaced explicit checksum policy")
			}
		})
	}
	t.Setenv("GOSUMDB", "") // Register restoration before testing an absent setting.
	if err := os.Unsetenv("GOSUMDB"); err != nil {
		t.Fatal(err)
	}
	for _, setting := range loadEnvironment(nil) {
		if strings.HasPrefix(setting, "GOSUMDB=") {
			t.Fatalf("loader replaced default checksum policy: %s", setting)
		}
	}
}

func TestLoadHybridExportDataIdentity(t *testing.T) {
	t.Parallel()
	config := moduleFixture(t, `import (
 "net/url"
 "github.com/stacklok/mecatl/kernel/codec"
 "github.com/stacklok/mecatl/kernel/values"
)
type Record struct { Value values.Value }
var LocalURL url.URL
var LocalLimits codec.Limits
`)
	config.Emit = "clone,equal"
	module := filepath.Dir(config.Dir)
	writeFixture(t, filepath.Join(module, "values/value.go"), `//go:generate go -C ../.. run ./internal/dtogen/cmd/dtogen -dir kernel/values -types Value -emit clone,equal -out zz_data_generated.go
package values
import "github.com/stacklok/mecatl/kernel/codec"
type Value struct { private []byte }
var SharedLimits codec.Limits
`)
	loaded, err := Load(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	pkg := loaded.Package
	owner, codecPkg, urlPkg := pkg.Imports["github.com/stacklok/mecatl/kernel/values"], pkg.Imports[codecImportPath], pkg.Imports["net/url"]
	for source, checked := range map[string]*packages.Package{"declaring": pkg, "overlaid owner": owner} {
		if len(checked.Syntax) == 0 || checked.Types == nil {
			t.Fatalf("%s package not source-checked", source)
		}
	}
	for name, export := range map[string]*packages.Package{"codec": codecPkg, "net/url": urlPkg} {
		if export.ExportFile == "" || len(export.Syntax) != 0 || export.Types == nil {
			t.Fatalf("%s not loaded from export data: %q, %d files", name, export.ExportFile, len(export.Syntax))
		}
	}
	if owner.Imports[codecImportPath] != codecPkg {
		t.Fatal("codec package node not shared")
	}
	named := func(scope *types.Scope, name string) *types.Named {
		t.Helper()
		obj := scope.Lookup(name)
		if obj == nil {
			t.Fatalf("missing %s", name)
		}
		n, ok := obj.Type().(*types.Named)
		if !ok {
			t.Fatalf("%s is not named: %s", name, obj.Type())
		}
		return n
	}
	field := pkg.Types.Scope().Lookup("Record").Type().Underlying().(*types.Struct).Field(0)
	for _, check := range []struct {
		name      string
		got, want *types.Package
	}{
		{"source-checked owner", field.Type().(*types.Named).Obj().Pkg(), owner.Types},
		{"export stdlib", named(pkg.Types.Scope(), "LocalURL").Obj().Pkg(), urlPkg.Types},
		{"export kernel dependency", named(pkg.Types.Scope(), "LocalLimits").Obj().Pkg(), codecPkg.Types},
		{"export dependency seen by owner", named(owner.Types.Scope(), "SharedLimits").Obj().Pkg(), codecPkg.Types},
	} {
		if check.got != check.want {
			t.Fatalf("%s: *types.Package identity differs", check.name)
		}
	}
	visitDependencies(pkg, func(dep *packages.Package) {
		if dep.Types == nil || dep.Fset != pkg.Fset {
			t.Fatalf("%s: missing types or separate FileSet", dep.PkgPath)
		}
	})
}

func TestLoadExportDataSourceDocs(t *testing.T) {
	t.Parallel()
	cfg := viewFixture(t, "view")
	cfg.Types = []string{"RecordView"}
	writeFixture(t, filepath.Join(filepath.Dir(cfg.Dir), "data/data.go"), "package data\n// Record carries the DTO type doc.\ntype Record struct {\n\t// Data carries the DTO field doc.\n\tData []byte\n}\n")
	writeFixture(t, filepath.Join(cfg.Dir, "owner.go"), "package owner\nimport \"github.com/stacklok/mecatl/kernel/data\"\ntype RecordView struct{value *data.Record}\n")
	loaded, err := Load(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	dataPkg := loaded.Package.Imports["github.com/stacklok/mecatl/kernel/data"]
	if dataPkg.ExportFile == "" || len(dataPkg.Syntax) != 0 {
		t.Fatal("DTO package not loaded from export data")
	}
	out, err := render(loaded)
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range []string{"Record carries the DTO type doc.", "Data carries the DTO field doc."} {
		if !strings.Contains(string(out), doc) {
			t.Fatalf("missing source doc %q:\n%s", doc, out)
		}
	}
}

func TestLoadPrimitiveTrimpath(t *testing.T) {
	t.Parallel()
	goenvFile := filepath.Join(t.TempDir(), "go.env")
	writeFixture(t, goenvFile, "GOFLAGS=-mod=readonly -trimpath\n")
	withoutGOFLAGS := func(extra ...string) []string {
		return slices.DeleteFunc(isolatedTestEnv(extra...), func(entry string) bool {
			return strings.HasPrefix(entry, "GOFLAGS=")
		})
	}
	var baseline string
	for _, test := range []struct {
		name   string
		env    []string
		source bool
	}{
		{"export data", isolatedTestEnv("GOFLAGS=-mod=readonly"), false},
		{"GOFLAGS trimpath", isolatedTestEnv("GOFLAGS=-mod=readonly -trimpath"), true},
		{"GOENV trimpath", withoutGOFLAGS("GOENV=" + goenvFile), true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := primitiveFixture(t, `import "github.com/stacklok/mecatl/kernel/value"; type Record struct{ V value.Value `+"`cbor:\"v\"`"+` }`)
			cfg.Env = test.env
			loaded, err := Load(context.Background(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			valuePkg := loaded.Package.Imports[valueImportPath]
			if got := len(valuePkg.Syntax) != 0; got != test.source {
				t.Fatalf("value source-checked = %t, want %t", got, test.source)
			}
			if _, err := render(loaded); err != nil {
				t.Fatal(err)
			}
			if err := Generate(context.Background(), cfg); err != nil {
				t.Fatal(err)
			}
			got := readFixture(t, filepath.Join(cfg.Dir, cfg.Output))
			if baseline == "" {
				baseline = got
			} else if got != baseline {
				t.Fatalf("%s generated bytes differed from export-data baseline", test.name)
			}
		})
	}
	t.Run("trimpath rejects invalid signature and foreign provenance", func(t *testing.T) {
		t.Parallel()
		cfg := primitiveFixture(t, `import "github.com/stacklok/mecatl/kernel/value"; type Record struct{ V value.Value `+"`cbor:\"v\"`"+` }`)
		cfg.Env = isolatedTestEnv("GOFLAGS=-mod=readonly -trimpath")
		loaded, err := Load(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		owner := loaded.Package.Imports[valueImportPath]
		if len(owner.Syntax) == 0 {
			t.Fatal("expected value package to be source-checked under -trimpath")
		}
		// Foreign method position must still fail provenance validation under -trimpath.
		original := owner.Types.Scope().Lookup("Value").Type().(*types.Named)
		foreignPos := owner.Fset.AddFile(filepath.Join(cfg.Dir, "impostor.go"), -1, 1).Pos(0)
		mutated := types.NewNamed(types.NewTypeName(original.Obj().Pos(), owner.Types, "Value", nil), original.Underlying(), nil)
		remap := func(typ types.Type) types.Type {
			if types.Identical(typ, original) {
				return mutated
			}
			if types.Identical(typ, types.NewPointer(original)) {
				return types.NewPointer(mutated)
			}
			return typ
		}
		for i := 0; i < original.NumMethods(); i++ {
			fn := original.Method(i)
			sig := fn.Type().(*types.Signature)
			params := make([]*types.Var, sig.Params().Len())
			for j := range params {
				params[j] = types.NewVar(fn.Pos(), owner.Types, "", remap(sig.Params().At(j).Type()))
			}
			results := make([]*types.Var, sig.Results().Len())
			for j := range results {
				results[j] = types.NewVar(fn.Pos(), owner.Types, "", remap(sig.Results().At(j).Type()))
			}
			pos := fn.Pos()
			if fn.Name() == "Clone" {
				pos = foreignPos
			}
			methodSig := types.NewSignatureType(types.NewVar(fn.Pos(), owner.Types, "", remap(sig.Recv().Type())), nil, nil, types.NewTuple(params...), types.NewTuple(results...), sig.Variadic())
			mutated.AddMethod(types.NewFunc(pos, owner.Types, fn.Name(), methodSig))
		}
		root := loaded.Roots[0]
		root.SetUnderlying(types.NewStruct([]*types.Var{types.NewField(root.Obj().Pos(), loaded.Package.Types, "V", mutated, false)}, []string{`cbor:"v"`}))
		if _, err := render(loaded); err == nil || !strings.Contains(err.Error(), "primitive method provenance mismatch") {
			t.Fatalf("foreign provenance accepted under -trimpath: %v", err)
		}
		// Mutating Clone signature on disk must still fail under -trimpath.
		valuePath := filepath.Join(filepath.Dir(cfg.Dir), "value/value.go")
		data := readFixture(t, valuePath)
		writeFixture(t, valuePath, strings.Replace(data, "Clone() Value", "Clone(extra ...int) Value", 1))
		if err := Generate(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "invalid Clone signature") {
			t.Fatalf("invalid signature accepted under -trimpath: %v", err)
		}
	})
}

func TestLoadConfigEnvIsRunScoped(t *testing.T) {
	t.Parallel()
	base := []string{"GOWORK=/poison", "A=1", "GOWORK=/again"}
	if got := loadEnvironment(base); !slices.Equal(got, []string{"A=1", "GOWORK=off"}) || !slices.Equal(base, []string{"GOWORK=/poison", "A=1", "GOWORK=/again"}) {
		t.Fatalf("loadEnvironment: got %q, base %q", got, base)
	}
	config := executableFixture(t, callers)
	poison := filepath.Join(t.TempDir(), "poison")
	writeFixture(t, poison, "not valid Go configuration")
	writeFixture(t, filepath.Join(config.Dir, "owner.go"), "//go:build codecfixture\n\npackage owner\n"+callers)
	writeFixture(t, filepath.Join(config.Dir, "aaa_inactive.go"), "//go:build !codecfixture\n\npackage inactive\nnot valid Go\n")
	writeFixture(t, filepath.Join(config.Dir, "tagged.go"), "//go:build codecfixture\n\npackage owner\ntype Tagged struct {}\n")
	writeFixture(t, filepath.Join(config.Dir, "registry.go"), "//go:generate go -C ../.. run "+generatorCommand+" -dir kernel/owner -types Record,Tagged -emit cbor,clone,equal -out "+config.Output+"\npackage owner\n")
	// Add a build-tagged view target so bootstrapViewOverlays -> bootstrapHybrid
	// must also honor the run-scoped environment.
	viewDir := filepath.Join(filepath.Dir(config.Dir), "viewpkg")
	writeFixture(t, filepath.Join(viewDir, "view.go"), "//go:build codecfixture\n\npackage viewpkg\nimport \"github.com/stacklok/mecatl/kernel/owner\"\n//dtogen:include\ntype RecordView struct { value *owner.Record }\nvar _ = RecordView{}.Value()\n")
	writeFixture(t, filepath.Join(viewDir, "aaa_inactive.go"), "//go:build !codecfixture\n\npackage inactive\nnot valid Go\n")
	writeFixture(t, filepath.Join(viewDir, "registry.go"), "//go:generate go -C ../.. run "+generatorCommand+" -dir kernel/viewpkg -emit view -out zz_views_generated.go\npackage viewpkg\n")
	config.Types = append(config.Types, "Tagged")
	env := isolatedTestEnv("GOWORK="+poison, "GOFLAGS=-mod=readonly -tags=codecfixture")
	original := slices.Clone(env)
	config.Env = env
	if _, err := Load(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	if err := Generate(context.Background(), config); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(env, original) {
		t.Fatal("LoadConfig.Env was modified")
	}
	if !strings.Contains(readFixture(t, filepath.Join(config.Dir, config.Output)), "func (v Tagged) Clone() Tagged") {
		t.Fatal("tagged root not generated")
	}
	root := filepath.Dir(filepath.Dir(config.Dir))
	if err := generateRepository(context.Background(), root, false, env); err != nil {
		t.Fatalf("run-scoped repository generate: %v", err)
	}
	if !strings.Contains(readFixture(t, filepath.Join(viewDir, "zz_views_generated.go")), "func (v RecordView) Value() string") {
		t.Fatal("tagged view target not generated")
	}
	if err := generateRepository(context.Background(), root, true, env); err != nil {
		t.Fatalf("run-scoped environment: %v", err)
	}
	if err := generateRepository(context.Background(), root, true, isolatedTestEnv()); err == nil || !strings.Contains(err.Error(), "inactive") {
		t.Fatalf("ambient environment without tags: %v", err)
	}
}

func TestTestEnvironmentControlsPoisonedAmbient(t *testing.T) {
	for _, key := range []string{"GOWORK", "GOENV", "GOFLAGS", "GOPACKAGESDRIVER"} {
		t.Setenv(key, "/invalid/ambient")
	}
	config := moduleFixture(t, callers) // Test setup, not production, isolates ambient Go settings.
	if _, err := Load(context.Background(), config); err != nil {
		t.Fatal(err)
	}
}

func TestLoadTargetsBatchIsolatesOwners(t *testing.T) {
	t.Parallel()
	config := moduleFixture(t, "import \"github.com/stacklok/mecatl/kernel/shared\"\ntype Record struct { V shared.Value }\n")
	config.Emit = "clone,equal"
	module := filepath.Dir(config.Dir)
	second := LoadConfig{Dir: filepath.Join(module, "second"), Types: []string{"Other"}, Output: config.Output, Emit: config.Emit, Env: config.Env}
	writeFixture(t, filepath.Join(second.Dir, "second.go"), "package second\nimport \"github.com/stacklok/mecatl/kernel/shared\"\ntype Other struct { V []shared.Value }\n")
	writeFixture(t, filepath.Join(module, "shared/value.go"), "//go:generate go -C ../.. run "+generatorCommand+" -dir kernel/shared -types Value -emit clone,equal -out zz_data_generated.go\npackage shared\ntype Value struct { Items []byte }\n")
	sharedPath := "github.com/stacklok/mecatl/kernel/shared"
	loaded, err := loadTargets(context.Background(), []LoadConfig{config, second}, loadEnvironment(config.Env))
	if err != nil {
		t.Fatal(err)
	}
	a, b := loaded[0].Owners[sharedPath], loaded[1].Owners[sharedPath]
	if a == nil || b == nil || a == b || len(loaded[0].Prerequisites) != 1 || len(loaded[1].Prerequisites) != 1 {
		t.Fatalf("shared prerequisite owner not loaded per target: %p %p", a, b)
	}
	if loaded[0].Package.Fset != loaded[1].Package.Fset || !slices.Equal(a.Names, []string{"Value"}) || !slices.Equal(b.Names, []string{"Value"}) {
		t.Fatal("module batch not shared or prerequisite names not recorded")
	}
	artifacts, err := renderTargets(context.Background(), []LoadConfig{config, second}, loadEnvironment(config.Env))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, artifact := range artifacts {
		paths = append(paths, artifact.path)
	}
	want := []string{filepath.Join(module, "shared/zz_data_generated.go"), filepath.Join(config.Dir, config.Output), filepath.Join(second.Dir, second.Output)}
	if !slices.Equal(paths, want) {
		t.Fatalf("artifact order: got %q, want %q", paths, want)
	}
}

func TestBootstrapHybridDependencyOrder(t *testing.T) {
	t.Parallel()
	config := withViews(t, moduleFixture(t, "type Record struct{}\n"), "view", "bytes.go")
	module := filepath.Dir(config.Dir)
	base, dependent := filepath.Join(module, "base"), filepath.Join(module, "dependent")
	// base already imports bytes (also imported by kernel/views) to verify that
	// both graphs share the same *types.Package for bytes.
	writeFixture(t, filepath.Join(base, "base.go"), "package base\nimport \"bytes\"\nvar _ = bytes.Equal\n")
	writeFixture(t, filepath.Join(dependent, "dependent.go"), "package dependent\nimport \"github.com/stacklok/mecatl/kernel/base\"\nvar Bootstrapped = base.Added()\n")
	output := filepath.Join(base, "zz_views_generated.go")
	overlay := map[string][]byte{output: []byte("package base\n")}
	var order []string
	var baseBytesPkg *types.Package
	cfg := &packages.Config{Context: context.Background(), Dir: module, Env: loadEnvironment(config.Env), Overlay: overlay}
	err := bootstrapHybrid(cfg, modulePatterns(module, []string{dependent, base}), func(pkg *packages.Package) error {
		order = append(order, pkg.Dir)
		switch pkg.Dir {
		case base:
			baseBytesPkg = pkg.Imports["bytes"].Types
			// Newly added runtime import (not present during initial go list) must
			// resolve cleanly so dependent sees the real views.Bytes type.
			overlay[output] = []byte("package base\nimport dtogenViews \"github.com/stacklok/mecatl/kernel/views\"\nfunc Added() dtogenViews.Bytes { panic(\"load-only\") }\n")
		case dependent:
			got := pkg.Types.Scope().Lookup("Bootstrapped").Type()
			named, ok := got.(*types.Named)
			if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != viewsImportPath || named.Obj().Name() != "Bytes" {
				t.Errorf("dependent did not resolve base's added import: %s", got)
			}
			viewsPkg := pkg.Imports["github.com/stacklok/mecatl/kernel/base"].Imports[viewsImportPath]
			if viewsPkg == nil || viewsPkg.Imports["bytes"] == nil || viewsPkg.Imports["bytes"].Types != baseBytesPkg {
				t.Errorf("added import did not share existing *types.Package for bytes")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{base, dependent}) {
		t.Fatalf("visit order: %q", order)
	}
}

func TestTypecheckArtifactsRejectsCompileFailures(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, artifact, dependency, reason string }{
		{"artifact", "package owner\nvar _ int = \"generated\"\n", "", "cannot use"},
		{"dependency", "package owner\nimport \"github.com/stacklok/mecatl/kernel/broken\"\nvar _ = broken.Value\n", "package broken\nvar Value MissingDependencyType\n", "MissingDependencyType"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			config := moduleFixture(t, "type Record struct{}\n")
			if test.dependency != "" {
				writeFixture(t, filepath.Join(filepath.Dir(config.Dir), "broken/value.go"), test.dependency)
			}
			path := filepath.Join(config.Dir, config.Output)
			err := typecheckArtifacts(context.Background(), []artifact{{path, []byte(test.artifact)}}, map[string][]byte{path: []byte(test.artifact)}, loadEnvironment(config.Env))
			if err == nil || !strings.Contains(err.Error(), "typecheck generated output") || !strings.Contains(err.Error(), test.reason) {
				t.Fatalf("got %v; want %q", err, test.reason)
			}
		})
	}
}
