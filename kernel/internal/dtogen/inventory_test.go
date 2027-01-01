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
	t.Parallel()
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "owner/doc.go"), "//go:generate go -C .. run ./internal/cborgen/cmd/cborgen -dir owner -types Record -out zz_cbor_generated.go\npackage owner\n")
	if _, err := discoverTargets(root); err == nil || !strings.Contains(err.Error(), "obsolete cborgen declaration") {
		t.Fatal("old declaration silently ignored", err)
	}
}

func TestRepositoryDirectiveValidation(t *testing.T) {
	t.Parallel()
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
			t.Parallel()
			root := t.TempDir()
			writeFixture(t, filepath.Join(root, "owner/owner.go"), tc.directive+"\npackage owner\n")
			before := repositoryState(t, root)
			for _, check := range []bool{false, true} {
				err := generateRepository(context.Background(), root, check, isolatedTestEnv())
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

// inventoryRepository is a small kernel-shaped repository (stub codec, one owner
// with its literal directive, two //dtogen:include roots in separate files, and
// an init trap proving the generator never executes owner code). Only checks that
// never compile generated code use it; the shipped repository covers that.
func inventoryRepository(t *testing.T, emit string) (root, owner string) {
	t.Helper()
	cfg := moduleFixture(t, "\n//dtogen:include\ntype Sample struct { Label string `cbor:\"label\"`; Tags []string `cbor:\"tags\"` }\n")
	owner = cfg.Dir
	// moduleFixture anchors the synthetic repository root one level above kernel/.
	root = filepath.Dir(filepath.Dir(owner))
	writeFixture(t, filepath.Join(owner, "doc.go"), "//go:generate go -C ../.. run "+generatorCommand+" -dir kernel/owner -emit "+emit+" -out "+cfg.Output+"\n\n// Package owner is an inventory fixture.\npackage owner\n")
	writeFixture(t, filepath.Join(owner, "catalog.go"), "package owner\n\n//dtogen:include\ntype Catalog struct { Names []string `cbor:\"names\"` }\n")
	writeFixture(t, filepath.Join(owner, "init_trap.go"), "package owner\nfunc init(){panic(\"generator executed owner initialization\")}\n")
	return root, owner
}

// repoCheck runs repository generation in process. Failures and checks must
// leave the repository untouched.
func repoCheck(t *testing.T, root string, check bool, want string) {
	t.Helper()
	before := repositoryState(t, root)
	err := generateRepository(context.Background(), root, check, isolatedTestEnv())
	if want == "" {
		if err != nil {
			t.Fatalf("check=%t: %v", check, err)
		}
	} else if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("check=%t: got %v; want %s", check, err, want)
	}
	if (check || want != "") && !reflect.DeepEqual(before, repositoryState(t, root)) {
		t.Fatalf("check=%t modified repository", check)
	}
}

// runCommand runs name in dir with the isolated environment, expecting success
// when want is empty and otherwise failing output containing want.
func runCommand(t *testing.T, dir, want string, nonmutating bool, name string, args ...string) {
	t.Helper()
	before := repositoryState(t, dir)
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = isolatedTestEnv()
	out, err := cmd.CombinedOutput()
	if want == "" {
		if err != nil {
			t.Fatalf("%s %s: %s %v", name, strings.Join(args, " "), out, err)
		}
	} else if err == nil || !strings.Contains(string(out), want) {
		t.Fatalf("%s %s: got %s, %v; want %s", name, strings.Join(args, " "), out, err, want)
	}
	if nonmutating && !reflect.DeepEqual(before, repositoryState(t, dir)) {
		t.Fatalf("%s %s modified repository", name, strings.Join(args, " "))
	}
}

func TestGenerationAndFreshness(t *testing.T) {
	t.Parallel()
	t.Run("shipped repository", func(t *testing.T) {
		t.Parallel()
		root := copiedRepository(t)
		owner := filepath.Join(root, "codec/internal/fixture")
		output := filepath.Join(owner, "zz_cbor_generated.go")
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
		writeFixture(t, filepath.Join(owner, "authored.go"), "package fixture\n// "+GeneratedMarker+"\nconst Authored = true\n")
		// Inventory semantics run in process; CLI and go generate runs cover wiring.
		binary := buildCLI(t)
		runCommand(t, root, "", false, binary, "-repo", ".")
		first, err := os.ReadFile(output)
		if err != nil {
			t.Fatal(err)
		}
		runCommand(t, root, "", false, binary, "-repo", ".")
		second, err := os.ReadFile(output)
		if err != nil || string(first) != string(second) {
			t.Fatal("CLI regeneration is not deterministic", err)
		}
		runCommand(t, root, "", true, binary, "-repo", ".", "-check")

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
			repoCheck(t, root, true, want)
			repoCheck(t, root, false, "")
			for path, want := range artifacts {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Fatalf("whole-owner bootstrap changed %s: %v", path, err)
				}
			}
		}

		if err := os.Remove(output); err != nil {
			t.Fatal(err)
		}
		runCommand(t, root, "missing data output", true, binary, "-repo", ".", "-check")
		runCommand(t, root, "", false, binary, "-repo", ".")
		if got, err := os.ReadFile(output); err != nil || string(got) != string(first) {
			t.Fatal("CLI failed to recover missing output", err)
		}

		// The literal directive must work with Go itself, not just discovery.
		if err := os.Remove(output); err != nil {
			t.Fatal(err)
		}
		runCommand(t, root, "", false, "go", "generate", "./codec/internal/fixture")
		repoCheck(t, root, true, "")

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
		runCommand(t, root, "", false, "go", "test", "-mod=readonly", "./codec/internal/fixture")
	})

	// Drift and inventory checks share no state, so each gets a small repository
	// that is generated fresh before the mutation under test.
	fresh := func(t *testing.T) (root, owner, output, first string) {
		t.Helper()
		root, owner = inventoryRepository(t, "clone,equal")
		output = filepath.Join(owner, "zz_cbor_generated.go")
		repoCheck(t, root, false, "")
		first = readFixture(t, output)
		repoCheck(t, root, true, "")
		return root, owner, output, first
	}
	t.Run("unmarked output", func(t *testing.T) {
		t.Parallel()
		root, _, output, first := fresh(t)
		writeFixture(t, output, "// Code generated by cborgen. DO NOT EDIT.\nnot Go syntax")
		repoCheck(t, root, true, "refusing unmarked output")
		repoCheck(t, root, false, "refusing unmarked output")
		writeFixture(t, output, first)
		repoCheck(t, root, true, "")
	})
	for _, tc := range []struct{ name, content string }{
		{"modified", "\n// drift\n"},
		{"broken", GeneratedMarker + "\nnot Go syntax"},
		{"stale", GeneratedMarker + "\npackage owner\nvar Old Undefined\n"},
	} {
		t.Run("drift "+tc.name, func(t *testing.T) {
			t.Parallel()
			root, _, output, first := fresh(t)
			content := tc.content
			if tc.name == "modified" {
				content = first + content
			}
			writeFixture(t, output, content)
			repoCheck(t, root, true, "stale data output")
			repoCheck(t, root, false, "")
			if got := readFixture(t, output); got != first {
				t.Fatal("generator failed to recover owned output")
			}
		})
	}
	t.Run("extra output in owner directory", func(t *testing.T) {
		t.Parallel()
		root, owner, _, _ := fresh(t)
		writeFixture(t, filepath.Join(owner, "extra.go"), GeneratedMarker+"\npackage obsolete\n")
		repoCheck(t, root, true, "extra data output")
	})
	t.Run("obsolete output outside owner", func(t *testing.T) {
		t.Parallel()
		root, _, _, _ := fresh(t)
		orphan := filepath.Join(root, "removed/obsolete.go")
		writeFixture(t, orphan, GeneratedMarker+"\npackage obsolete\n")
		repoCheck(t, root, true, "extra data output")
		// Orphan enforcement belongs to check, never local generation.
		repoCheck(t, root, false, "")
		if got := readFixture(t, orphan); got != GeneratedMarker+"\npackage obsolete\n" {
			t.Fatal("generation touched orphan output")
		}
	})
	// Removing a root changes bytes; removing the whole target changes inventory.
	t.Run("removed include marker", func(t *testing.T) {
		t.Parallel()
		root, owner, _, _ := fresh(t)
		catalog := filepath.Join(owner, "catalog.go")
		marked := readFixture(t, catalog)
		if strings.Count(marked, "//dtogen:include\n") != 1 {
			t.Fatal("expected one Catalog root marker")
		}
		writeFixture(t, catalog, strings.Replace(marked, "//dtogen:include\n", "", 1))
		repoCheck(t, root, true, "stale data output")
	})
	t.Run("removed directive", func(t *testing.T) {
		t.Parallel()
		root, owner, _, _ := fresh(t)
		writeFixture(t, filepath.Join(owner, "doc.go"), "package owner\n")
		repoCheck(t, root, true, "extra data output")
	})
	t.Run("handwritten type error", func(t *testing.T) {
		t.Parallel()
		root, owner, _, _ := fresh(t)
		writeFixture(t, filepath.Join(owner, "bad.go"), "package owner\nvar Handwritten UndefinedHandwritten\n")
		repoCheck(t, root, false, "UndefinedHandwritten")
	})
	// These rejections are CBOR-specific and occur before artifact type-checking,
	// so a stub codec suffices; a prior marked output proves nothing is replaced.
	rejected := func(t *testing.T, bad, want string) {
		t.Helper()
		root, owner := inventoryRepository(t, "cbor,clone,equal")
		writeFixture(t, filepath.Join(owner, "zz_cbor_generated.go"), GeneratedMarker+"\npackage owner\n")
		writeFixture(t, filepath.Join(owner, "bad.go"), "package owner\n"+bad+"\n")
		repoCheck(t, root, false, want)
	}
	t.Run("unsupported schema", func(t *testing.T) {
		t.Parallel()
		rejected(t, "//dtogen:include\ntype Unsupported struct { V int `cbor:\"v\"` }", "fixed-width")
	})
	for _, declaration := range []string{
		"func (*Sample) Clone() Sample { return Sample{} }",
		"func (Sample) AppendCBOR() {}",
	} {
		t.Run("collision "+declaration, func(t *testing.T) {
			t.Parallel()
			rejected(t, declaration, "collides with generated")
		})
	}
}
