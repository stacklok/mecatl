package dtogen

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// copiedRepository exercises the shipped CLI, go:generate directives, inventory,
// and real runtime inside an isolated copy of the kernel module tree.
func copiedRepository(t *testing.T) string {
	t.Helper()
	isolateGoEnvironment(t)
	root := t.TempDir()
	source, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	copyFile := func(path string) {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(source, path))
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(root, path), string(data))
	}
	for _, path := range []string{"go.mod", "go.sum"} {
		copyFile(path)
	}
	for _, dir := range []string{"internal/dtogen", "id", "codec", "contentid", "session/id", "history/format"} {
		err := filepath.WalkDir(filepath.Join(source, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() && strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") && entry.Name() != "zz_cbor_generated.go" {
				rel, err := filepath.Rel(source, path)
				if err != nil {
					return err
				}
				copyFile(rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return root
}

type fileState struct {
	data    string
	mode    fs.FileMode
	modTime time.Time
}

func repositoryState(t *testing.T, root string) map[string]fileState {
	t.Helper()
	state := map[string]fileState{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		state[path] = fileState{string(data), info.Mode(), info.ModTime()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestObsoleteGeneratorDeclarationRejected(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "owner/doc.go"), "//go:generate go -C .. run ./internal/cborgen/cmd/cborgen -dir owner -types Record -out zz_cbor_generated.go\npackage owner\n")
	if _, err := discoverTargets(root); err == nil || !strings.Contains(err.Error(), "obsolete cborgen declaration") {
		t.Fatal("old declaration silently ignored", err)
	}
}

func TestRepositoryDirectiveValidation(t *testing.T) {
	const invocation = "//go:generate go -C .. run ./internal/dtogen/cmd/dtogen -emit cbor,clone,equal "
	for _, tc := range []struct{ name, directive, reason string }{
		{"variable", invocation + "-dir owner -types Record -out $GOFILE.go", "literal unquoted"},
		{"quoted roots", invocation + "-dir owner -types \"Record\" -out generated.go", "literal unquoted"},
		{"unknown option", invocation + "-directory owner", "flag provided but not defined"},
		{"extra argument", invocation + "-dir owner -types Record -out generated.go extra", "require declaring-package"},
		{"absolute directory", invocation + "-dir /owner -types Record -out generated.go", "require declaring-package"},
		{"escaping directory", invocation + "-dir ../owner -types Record -out generated.go", "require declaring-package"},
		{"escaping output", invocation + "-dir owner -types Record -out ../generated.go", "package-local"},
		{"empty output", invocation + "-dir owner -types Record", "package-local"},
		{"wrong working directory", strings.Replace(invocation, "-C ..", "-C .", 1), "expected go -C"},
		{"duplicate output", strings.Repeat(invocation+"-dir owner -types Record -out generated.go\n", 2), "one data output per package"},
		{"multiple outputs", invocation + "-dir owner -types Record -out generated.go\n" + invocation + "-dir owner -types Other -out other.go\n", "one data output per package"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeFixture(t, filepath.Join(root, "owner/owner.go"), tc.directive+"\npackage owner\n")
			before := repositoryState(t, root)
			for _, check := range []bool{false, true} {
				err := GenerateRepository(context.Background(), root, check)
				if err == nil || !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("check=%v: %v; want %s", check, err, tc.reason)
				}
				if !reflect.DeepEqual(before, repositoryState(t, root)) {
					t.Fatal("invalid directive modified repository")
				}
			}
		})
	}
}

func TestGenerationAndFreshness(t *testing.T) {
	root := copiedRepository(t)
	owner := filepath.Join(root, "codec/internal/fixture")
	output := filepath.Join(owner, "zz_cbor_generated.go")
	inventory := filepath.Join(owner, "doc.go")
	initialInventory, err := os.ReadFile(inventory)
	if err != nil {
		t.Fatal(err)
	}
	catalog := filepath.Join(owner, "catalog.go")
	initialCatalog, err := os.ReadFile(catalog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(initialCatalog), "//dtogen:include\n") != 1 {
		t.Fatal("expected one Catalog root marker")
	}
	// Wrappers exercise all public generated APIs in the regeneration overlay.
	writeFixture(t, filepath.Join(owner, "wrapper.go"), `package fixture
import "github.com/stacklok/mecatl/kernel/codec"
func roundtrip(v Sample, l codec.Limits) (Sample,error) {
 if err:=codec.Check(v,l);err!=nil{return Sample{},err}
 b,err:=codec.Encode(v.Clone(),l);if err!=nil{return Sample{},err}
 w,err:=codec.Decode[Sample](b,l);if err==nil&&!v.Equal(w){panic("unequal")};return w,err
}
`)
	trap := filepath.Join(owner, "init_trap.go")
	writeFixture(t, trap, "package fixture\nfunc init(){panic(\"generator executed owner initialization\")}\n")
	sibling := filepath.Join(owner, "authored.go")
	writeFixture(t, sibling, "package fixture\n// "+GeneratedMarker+"\nconst Authored = true\n")
	run := func(t *testing.T, want string, nonmutating bool, args ...string) {
		t.Helper()
		before := repositoryState(t, root)
		cmd := exec.Command("go", args...)
		cmd.Dir = root
		cmd.Env = loadEnvironment()
		out, err := cmd.CombinedOutput()
		if want == "" {
			if err != nil {
				t.Fatalf("go %s: %s %v", strings.Join(args, " "), out, err)
			}
		} else if err == nil || !strings.Contains(string(out), want) {
			t.Fatalf("go %s: got %s, %v; want %s", strings.Join(args, " "), out, err, want)
		}
		if nonmutating && !reflect.DeepEqual(before, repositoryState(t, root)) {
			t.Fatalf("go %s modified copied repository", strings.Join(args, " "))
		}
	}
	// Inventory semantics run in process; CLI and go generate runs cover wiring.
	repo := func(t *testing.T, check bool, want string) {
		t.Helper()
		before := repositoryState(t, root)
		err := GenerateRepository(context.Background(), root, check)
		if want == "" {
			if err != nil {
				t.Fatalf("check=%t: %v", check, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("check=%t: got %v; want %s", check, err, want)
		}
		if (check || want != "") && !reflect.DeepEqual(before, repositoryState(t, root)) {
			t.Fatalf("check=%t modified copied repository", check)
		}
	}
	run(t, "", false, "run", "./internal/dtogen/cmd/dtogen", "-repo", ".")
	first, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	run(t, "", false, "run", "./internal/dtogen/cmd/dtogen", "-repo", ".")
	second, err := os.ReadFile(output)
	if err != nil || string(first) != string(second) {
		t.Fatal("CLI regeneration is not deterministic", err)
	}
	run(t, "", true, "run", "./internal/dtogen/cmd/dtogen", "-repo", ".", "-check")

	// Bootstrap the complete shipped owner graph, not just a synthetic family or
	// one leaf artifact. Every declared output is absent or corrupt together.
	targets, err := discoverTargets(root)
	if err != nil {
		t.Fatal(err)
	}
	artifacts := make(map[string]string, len(targets))
	for _, target := range targets {
		path := filepath.Join(target.Dir, target.Output)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		artifacts[path] = string(data)
	}
	for _, corrupt := range []bool{false, true} {
		for path := range artifacts {
			if corrupt {
				writeFixture(t, path, GeneratedMarker+"\nnot valid Go")
			} else if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		want := "missing data output"
		if corrupt {
			want = "stale data output"
		}
		repo(t, true, want)
		repo(t, false, "")
		for path, want := range artifacts {
			got, err := os.ReadFile(path)
			if err != nil || string(got) != want {
				t.Fatalf("whole-owner bootstrap changed %s: %v", path, err)
			}
		}
	}

	writeFixture(t, output, "// Code generated by cborgen. DO NOT EDIT.\nnot Go syntax")
	repo(t, true, "refusing unmarked output")
	repo(t, false, "refusing unmarked output")
	writeFixture(t, output, string(first))

	for _, tc := range []struct{ name, content string }{
		{"modified", string(first) + "\n// drift\n"},
		{"broken", GeneratedMarker + "\nnot Go syntax"},
		{"stale", GeneratedMarker + "\npackage fixture\nvar Old Undefined\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFixture(t, output, tc.content)
			repo(t, true, "stale data output")
			repo(t, false, "")
			got, err := os.ReadFile(output)
			if err != nil || string(got) != string(first) {
				t.Fatal("generator failed to recover owned output", err)
			}
		})
	}
	if err := os.Remove(output); err != nil {
		t.Fatal(err)
	}
	run(t, "missing data output", true, "run", "./internal/dtogen/cmd/dtogen", "-repo", ".", "-check")
	run(t, "", false, "run", "./internal/dtogen/cmd/dtogen", "-repo", ".")

	for _, path := range []string{filepath.Join(owner, "extra.go"), filepath.Join(root, "removed/obsolete.go")} {
		writeFixture(t, path, GeneratedMarker+"\npackage obsolete\n")
		repo(t, true, "extra data output")
		if strings.Contains(path, "removed") {
			// Orphan enforcement belongs to check, never local generation.
			repo(t, false, "")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	// Removing a root changes bytes; removing the whole target changes inventory.
	writeFixture(t, catalog, strings.Replace(string(initialCatalog), "//dtogen:include\n", "", 1))
	repo(t, true, "stale data output")
	writeFixture(t, catalog, string(initialCatalog))
	writeFixture(t, inventory, "package fixture\n")
	repo(t, true, "extra data output")
	writeFixture(t, inventory, string(initialInventory))

	bad := filepath.Join(owner, "bad.go")
	writeFixture(t, bad, "package fixture\nvar Handwritten UndefinedHandwritten\n")
	repo(t, false, "UndefinedHandwritten")
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, bad, "package fixture\n//dtogen:include\ntype Unsupported struct { V int `cbor:\"v\"` }\n")
	repo(t, false, "fixed-width")
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, inventory, string(initialInventory))
	for _, declaration := range []string{
		"func (*Sample) Clone() Sample { return Sample{} }",
		"func (Sample) AppendCBOR() {}",
	} {
		writeFixture(t, bad, "package fixture\n"+declaration+"\n")
		repo(t, false, "collides with generated")
	}
	if err := os.Remove(bad); err != nil {
		t.Fatal(err)
	}
	repo(t, true, "")

	// The literal directive must work with Go itself, not just discovery.
	if err := os.Remove(output); err != nil {
		t.Fatal(err)
	}
	run(t, "", false, "generate", "./codec/internal/fixture")
	repo(t, true, "")

	if err := os.Remove(trap); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(owner, "generated_test.go"), `package fixture
import("testing";"github.com/stacklok/mecatl/kernel/codec";"github.com/stacklok/mecatl/kernel/contentid")
func TestGeneratedOutput(t *testing.T){
 l:=codec.Limits{MaxBytes:10000,MaxStringBytes:100,MaxByteStringBytes:100,MaxArrayElements:100,MaxMapPairs:100,MaxDepth:20,MaxNodes:1000,MaxCollectionElements:1000}
 if _,err:=roundtrip(Sample{Label:"task"},l);err!=nil{t.Fatal(err)}
 c:=contentid.Sum([]byte("task"));v:=Link{Value:c}
 b,err:=codec.Encode(v.Clone(),l);if err!=nil||codec.Check(v,l)!=nil{t.Fatal("CID encode/check",err)}
 w,err:=codec.Decode[Link](b,l);if err!=nil||!v.Equal(w){t.Fatal("CID decode/equal",err)}
 if !Authored{t.Fatal("authored sibling lost")}
}
`)
	cmd := exec.Command("go", "test", "-mod=readonly", "./codec/internal/fixture")
	cmd.Dir = root
	cmd.Env = loadEnvironment()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("execute generated output: %s %v", out, err)
	}
}
