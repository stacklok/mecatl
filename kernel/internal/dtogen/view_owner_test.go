package dtogen

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// externalView is a two-module view fixture: a kernel-side view owner over DTOs
// that live, with their own clone/equal owner, in a replaced payloads module.
type externalView struct {
	cfg             LoadConfig
	module, root    string
	source          string
	outputs         []string
	registry, owner string
}

// externalViewFixture writes the fixture ungenerated. stub selects the
// dependency-free views runtime instead of the real codec and atmos trees, for
// checks that never compile generated code.
func externalViewFixture(t *testing.T, stub bool) externalView {
	t.Helper()
	fixture := viewFixture
	requires := "example.invalid/payloads v0.0.0\ngithub.com/jcalabro/atmos " + kernelRequireVersion(t, "github.com/jcalabro/atmos")
	if stub {
		fixture = viewStubFixture
		requires = "example.invalid/payloads v0.0.0"
	}
	cfg := fixture(t, "view")
	cfg.Types = append(cfg.Types, "ScopedChildView")
	module := filepath.Dir(cfg.Dir)
	root := filepath.Dir(module)
	writeFixture(t, filepath.Join(module, "go.mod"), "module github.com/stacklok/mecatl/kernel\n\ngo 1.27.3\n\nrequire (\n"+requires+"\n)\nreplace example.invalid/payloads => ../payloads\n")
	source := filepath.Join(root, "payloads/data/value.go")
	writeFixture(t, filepath.Join(root, "payloads/go.mod"), "module example.invalid/payloads\n\ngo 1.27.3\n")
	writeFixture(t, source, `//go:generate go -C ../.. run ./internal/dtogen/cmd/dtogen -dir payloads/data -types Record -emit clone,equal -out zz_data_generated.go
package data
// Record is external backing. Provisional: retain provider vocabulary.
type Record struct {
 // Title is optional provider spelling, not normalized.
 Title string
 Child Child
 Maybe *Child
 Children []Child
 OptionalBytes *[]byte
 OptionalChildren *[]Child
 Lookup map[string]*Child `+"`view:\"-\"`"+`
 Matrix [][]byte `+"`view:\"-\"`"+`
 Sibling []byte
}
type Child struct { Data []byte; Hidden struct { private []byte } `+"`view:\"-\"`"+` }
func NewChild(b []byte) Child { c:=Child{Data:b}; c.Hidden.private=[]byte{0xff,0,0x80}; return c }
func(c Child) HiddenBytes() []byte { return c.Hidden.private }
var _ = Record{}.Clone().Equal(Record{})
`)
	writeFixture(t, filepath.Join(cfg.Dir, "owner.go"), `package owner
import "example.invalid/payloads/data"
type RecordView struct { value *data.Record; scope string }
type ChildView struct { value *data.Child }
type ExtraView struct { value *data.Record; scope string }
type ScopedChildView struct { value *data.Child; scope string }
func(v RecordView) ScopedChild() ScopedChildView { if v.value==nil{return ScopedChildView{}};return ScopedChildView{value:&v.value.Child,scope:v.scope} }
func(v ScopedChildView) Scope()string{return v.scope}
func(v RecordView) Scope()string{return v.scope}
var _ data.Record = RecordView{}.MutableClone()
var _ data.Child = ScopedChildView{}.MutableClone()
var _ = RecordView{}.Title()
var _ = RecordView{}.Children().At
`)
	registry := filepath.Join(cfg.Dir, "registry.go")
	writeFixture(t, registry, "//go:generate go -C ../.. run "+generatorCommand+" -dir kernel/owner -emit view -types RecordView,ChildView,ScopedChildView -out "+cfg.Output+"\npackage owner\n")
	return externalView{
		cfg: cfg, module: module, root: root, source: source,
		outputs:  []string{filepath.Join(root, "payloads/data/zz_data_generated.go"), filepath.Join(cfg.Dir, cfg.Output)},
		registry: registry, owner: filepath.Join(cfg.Dir, "owner.go"),
	}
}

// generatedExternalView returns a stub fixture whose outputs are fresh for the repository check.
func generatedExternalView(t *testing.T) externalView {
	t.Helper()
	ext := externalViewFixture(t, true)
	if err := Generate(context.Background(), ext.cfg); err != nil {
		t.Fatal(err)
	}
	if err := generateRepository(context.Background(), ext.root, true, isolatedTestEnv()); err != nil {
		t.Fatal(err)
	}
	return ext
}

func TestViewExternalOwnerClosureAndFreshness(t *testing.T) {
	t.Parallel()
	t.Run("bootstrap and compile", func(t *testing.T) {
		t.Parallel()
		ext := externalViewFixture(t, false)
		cfg, module, root, source, outputs := ext.cfg, ext.module, ext.root, ext.source, ext.outputs
		ctx := context.Background()
		for _, prior := range []string{"", GeneratedMarker + "\nnot valid Go", GeneratedMarker + "\npackage data\nvar broken MissingType"} {
			if prior != "" {
				for _, path := range outputs {
					writeFixture(t, path, prior)
				}
			}
			// Traps prove the loader does not run either owner, even in a fresh closure.
			for _, dir := range []string{cfg.Dir, filepath.Dir(source)} {
				writeFixture(t, filepath.Join(dir, "trap.go"), "package "+map[bool]string{true: "owner", false: "data"}[dir == cfg.Dir]+"\nfunc init(){panic(\"owner executed\")}\n")
			}
			if err := Generate(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{cfg.Dir, filepath.Dir(source)} {
				if err := os.Remove(filepath.Join(dir, "trap.go")); err != nil {
					t.Fatal(err)
				}
			}
			if err := generateRepository(ctx, root, true, isolatedTestEnv()); err != nil {
				t.Fatal(err)
			}
		}
		if !strings.Contains(readFixture(t, outputs[1]), "Provisional: retain provider vocabulary") {
			t.Fatal("external docs lost")
		}
		writeFixture(t, filepath.Join(cfg.Dir, "owner_test.go"), `package owner
import("testing";"example.invalid/payloads/data")
func TestExternal(t *testing.T){x:=data.Record{Title:"external",Child:data.Child{Data:[]byte{1}},Maybe:&data.Child{},Children:[]data.Child{{Data:[]byte{2}}}};v:=RecordView{value:&x};if v.Title()!="external"||v.Child().Data().At(0)!=1||v.Children().At(0).Data().At(0)!=2{t.Fatal("projection")};if _,ok:=v.Maybe();!ok{t.Fatal("presence")};x=data.Record{};if v.Title()!=""{t.Fatal("view unexpectedly cloned")}}
`)
		writeFixture(t, filepath.Join(cfg.Dir, "mutable_clone_test.go"), viewMutableCloneBehaviorTest)
		runOwner(t, cfg, "")
		// Both ordinary freshness and the structural assertion notice a new field.
		oldSource := readFixture(t, source)
		writeFixture(t, source, strings.Replace(oldSource, "Title string", "Title string; Added bool", 1))
		cmd := exec.Command("go", "test", "-mod=readonly", "./owner", "-run", "^$")
		cmd.Dir = module
		cmd.Env = isolatedTestEnv()
		if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(output), "cannot convert") {
			t.Fatalf("stale shape compiled: %v\n%s", err, output)
		}
		before := repositoryState(t, root)
		if err := generateRepository(ctx, root, true, isolatedTestEnv()); err == nil || !strings.Contains(err.Error(), "stale data output") {
			t.Fatal("new field was not stale", err)
		}
		if !reflect.DeepEqual(before, repositoryState(t, root)) {
			t.Fatal("check changed artifacts")
		}
		if err := Generate(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(readFixture(t, outputs[1]), "func (v RecordView) Added() bool") {
			t.Fatal("new supported field lacks default getter")
		}
		writeFixture(t, filepath.Join(cfg.Dir, "added_test.go"), `package owner
 import("testing";"example.invalid/payloads/data")
 func TestNewFieldDefault(t *testing.T){v:=RecordView{value:&data.Record{Added:true}};if !v.Added()||(RecordView{}).Added(){t.Fatal("default getter value/zero")}}
 `)
		runOwner(t, cfg, "")
	})
	// Every stale check must be nonmutating, including policy, layout and owner docs.
	// Each change starts from its own freshly generated fixture.
	for _, change := range []struct {
		name string
		path func(externalView) string
		from string
		to   string
	}{
		{"field docs", func(e externalView) string { return e.source }, "Title is optional provider spelling", "Title is revised provider spelling"},
		{"type docs", func(e externalView) string { return e.source }, "Provisional: retain provider vocabulary", "Provisional: revisit provider vocabulary"},
		{"policy", func(e externalView) string { return e.source }, "Maybe *Child", "Maybe *Child `view:\"-\"`"},
		{"layout", func(e externalView) string { return e.owner }, "scope string", "scope string; extra uint64"},
		{"selection", func(e externalView) string { return e.registry }, "RecordView,ChildView", "RecordView,ChildView,ExtraView"},
	} {
		t.Run(change.name, func(t *testing.T) {
			t.Parallel()
			ext := generatedExternalView(t)
			ctx := context.Background()
			path := change.path(ext)
			old := readFixture(t, path)
			if !strings.Contains(old, change.from) {
				t.Fatal("bad replacement", change.from)
			}
			writeFixture(t, path, strings.Replace(old, change.from, change.to, 1))
			before := repositoryState(t, ext.root)
			if err := generateRepository(ctx, ext.root, true, isolatedTestEnv()); err == nil || !strings.Contains(err.Error(), "stale data output") {
				t.Fatal("expected stale data bytes", err)
			}
			if !reflect.DeepEqual(before, repositoryState(t, ext.root)) {
				t.Fatal("check wrote files")
			}
			// Direct generation retains its explicit selection; repository selection is source-owned.
			if change.name != "selection" {
				if err := Generate(ctx, ext.cfg); err != nil {
					t.Fatal(err)
				}
				if err := generateRepository(ctx, ext.root, true, isolatedTestEnv()); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	t.Run("removed view owner", func(t *testing.T) {
		t.Parallel()
		ext := generatedExternalView(t)
		writeFixture(t, ext.registry, "package owner\n")
		before := repositoryState(t, ext.root)
		if err := generateRepository(context.Background(), ext.root, true, isolatedTestEnv()); err == nil || !strings.Contains(err.Error(), "extra data output") {
			t.Fatal("removed view owner accepted", err)
		}
		if !reflect.DeepEqual(before, repositoryState(t, ext.root)) {
			t.Fatal("inventory check wrote files")
		}
	})
	t.Run("closure failure atomicity", func(t *testing.T) {
		t.Parallel()
		ext := generatedExternalView(t)
		// A view policy failure during closure bootstrap/load preserves BOTH earlier owners.
		old := readFixture(t, ext.source)
		writeFixture(t, ext.source, strings.Replace(old, "Title string", "Title map[string]map[string]string", 1))
		before := repositoryState(t, ext.root)
		if err := generateRepository(context.Background(), ext.root, false, isolatedTestEnv()); err == nil || !strings.Contains(err.Error(), "unsupported map element") {
			t.Fatalf("invalid view closure: %v", err)
		}
		if !reflect.DeepEqual(before, repositoryState(t, ext.root)) {
			t.Fatal("partial install after view policy failure")
		}
	})
}

func TestCLIViewOnly(t *testing.T) {
	t.Parallel()
	binary := buildCLI(t)
	cfg := viewFixture(t, "view")
	cmd := exec.Command(binary, "-dir", cfg.Dir, "-emit", "view", "-types", strings.Join(cfg.Types, ","), "-out", cfg.Output)
	cmd.Dir = t.TempDir()
	cmd.Env = isolatedTestEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("view-only CLI: %s %v", out, err)
	}
	for _, args := range [][]string{
		{"-dir", cfg.Dir, "-emit", "view", "-out", cfg.Output},
		{"-dir", cfg.Dir, "-emit", "view", "-types", "RecordView,ChildView", "-views", "views.json", "-out", cfg.Output},
	} {
		before := repositoryState(t, filepath.Dir(cfg.Dir))
		cmd := exec.Command(binary, args...)
		cmd.Env = isolatedTestEnv()
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("obsolete/missing selection accepted: %s", out)
		}
		if !reflect.DeepEqual(before, repositoryState(t, filepath.Dir(cfg.Dir))) {
			t.Fatal("invalid CLI wrote files")
		}
	}
	runOwner(t, cfg, "")
}

func TestViewConfigurationErrors(t *testing.T) {
	t.Parallel()
	const viewOnly = "view declarations require view-only -emit view"
	for _, tc := range []struct {
		emit  string
		types []string
		want  string
	}{
		{"view", nil, "select at least one root type"},
		{"view,clone", []string{"RecordView"}, viewOnly},
		{"cbor,view", []string{"RecordView"}, viewOnly},
		{"view,equal", []string{"RecordView"}, viewOnly},
		{"view", []string{"Missing"}, "root Missing is not a locally declared type"},
		{"view", []string{"Record"}, "retain backing/context in private nonembedded fields"},
	} {
		t.Run(tc.emit+strings.Join(tc.types, ","), func(t *testing.T) {
			t.Parallel()
			cfg := viewStubFixture(t, "view")
			cfg.Emit = tc.emit
			cfg.Types = tc.types
			before := repositoryState(t, filepath.Dir(cfg.Dir))
			if err := Generate(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
			if !reflect.DeepEqual(before, repositoryState(t, filepath.Dir(cfg.Dir))) {
				t.Fatal("invalid config wrote output")
			}
		})
	}
}
