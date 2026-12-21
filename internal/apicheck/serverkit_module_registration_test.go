package apicheck

import (
	"fmt"
	"go/build"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	"golang.org/x/mod/modfile"
)

// The serverkit module is published by the bounded module workflow (#3197). The
// workspace, the Taskfile, the publication helper and its workflow, and the CI
// change classifier each list it; a missing entry leaves the module out of the
// builds, out of a publication run or out of the CI publication check, with no
// error naming the gap. These checks name each registration and fail when one
// is missing (#3197, acceptance criterion 2).

// serverkitRegistration is one place that must list the serverkit module.
type serverkitRegistration struct {
	name string
	file string
	// present reports whether content lists the serverkit module.
	present func(content string) (bool, error)
	// drop removes the entry from content, as a planted violation for present.
	drop func(content string) string
}

var (
	pythonTupleOrder    = regexp.MustCompile(`(?s)\nORDER = \((.*?)\n\)`)
	pythonImports       = regexp.MustCompile(`(?s)\nIMPORTS = \{(.*?)\n\}`)
	pythonServerkitLine = regexp.MustCompile(`(?m)^\s*"serverkit": \((.*)\),\s*$`)
	pythonString        = regexp.MustCompile(`"([^"]*)"`)
	pythonComment       = regexp.MustCompile(`(?m)#.*$`)
)

func serverkitRegistrations() []serverkitRegistration {
	return []serverkitRegistration{
		{
			name: "go.work use",
			file: "go.work",
			present: func(content string) (bool, error) {
				uses, err := goWorkUses(content)
				return slices.Contains(uses, "./serverkit"), err
			},
			drop: func(content string) string { return strings.Replace(content, "use ./serverkit\n", "", 1) },
		},
		{
			name: "Taskfile GO_MODULES",
			file: "Taskfile.yml",
			present: func(content string) (bool, error) {
				var taskfile struct {
					Vars struct {
						GoModules []string `yaml:"GO_MODULES"`
					} `yaml:"vars"`
				}
				if err := yaml.Unmarshal([]byte(content), &taskfile); err != nil {
					return false, err
				}
				return slices.Contains(taskfile.Vars.GoModules, "serverkit"), nil
			},
			drop: func(content string) string {
				return replaceAfter(content, "\n  GO_MODULES:\n", "    - serverkit\n", "")
			},
		},
		{
			name: "module-publication.py ORDER",
			file: ".github/scripts/module-publication.py",
			present: func(content string) (bool, error) {
				block := pythonTupleOrder.FindStringSubmatch(content)
				if block == nil {
					return false, fmt.Errorf("no ORDER tuple")
				}
				return slices.Contains(pythonStrings(block[1]), "serverkit"), nil
			},
			drop: func(content string) string { return replaceAfter(content, "\nORDER = (", `"serverkit",`, "") },
		},
		{
			name: "module-publication.py IMPORTS",
			file: ".github/scripts/module-publication.py",
			present: func(content string) (bool, error) {
				suffixes, err := serverkitImports(content)
				return slices.Contains(suffixes, "/server"), err
			},
			drop: func(content string) string {
				return replaceAfter(content, "\nIMPORTS = {", `"serverkit": ("/server",),`, "")
			},
		},
		{
			name: "publish-modules.yml job",
			file: ".github/workflows/publish-modules.yml",
			present: func(content string) (bool, error) {
				var workflow struct {
					Jobs map[string]struct {
						Uses string            `yaml:"uses"`
						With map[string]string `yaml:"with"`
					} `yaml:"jobs"`
				}
				if err := yaml.Unmarshal([]byte(content), &workflow); err != nil {
					return false, err
				}
				job, ok := workflow.Jobs["serverkit"]
				return ok && job.Uses == "./.github/workflows/publish-module.yml" && job.With["module"] == "serverkit", nil
			},
			drop: func(content string) string {
				return strings.Replace(content, "      module: serverkit\n", "      module: adapters\n", 1)
			},
		},
		{
			name: "relevant-changes.sh module_publication",
			file: ".github/scripts/relevant-changes.sh",
			present: func(content string) (bool, error) {
				patterns, err := modulePublicationPatterns(content)
				return slices.Contains(patterns, "serverkit/go.mod") && slices.Contains(patterns, "serverkit/go.sum"), err
			},
			drop: func(content string) string {
				return strings.Replace(content, "|serverkit/go.mod|serverkit/go.sum", "", 1)
			},
		},
	}
}

// goWorkUses returns the directories of the use directives in a go.work file.
func goWorkUses(content string) ([]string, error) {
	work, err := modfile.ParseWork("go.work", []byte(content), nil)
	if err != nil {
		return nil, err
	}
	uses := make([]string, 0, len(work.Use))
	for _, use := range work.Use {
		uses = append(uses, use.Path)
	}
	return uses, nil
}

// replaceAfter replaces the first old after anchor; content is returned unchanged
// when either is missing.
func replaceAfter(content, anchor, old, replacement string) string {
	at := strings.Index(content, anchor)
	if at < 0 {
		return content
	}
	rest := content[at:]
	return content[:at] + strings.Replace(rest, old, replacement, 1)
}

// pythonStrings returns the double-quoted strings of source, ignoring comments.
func pythonStrings(source string) []string {
	var values []string
	for _, match := range pythonString.FindAllStringSubmatch(pythonComment.ReplaceAllString(source, ""), -1) {
		values = append(values, match[1])
	}
	return values
}

// serverkitImports returns the package suffixes IMPORTS lists for the serverkit
// module, the packages the public proof compiles from the published tag.
func serverkitImports(content string) ([]string, error) {
	block := pythonImports.FindStringSubmatch(content)
	if block == nil {
		return nil, fmt.Errorf("no IMPORTS mapping")
	}
	entry := pythonServerkitLine.FindStringSubmatch(block[1])
	if entry == nil {
		return nil, nil
	}
	return pythonStrings(entry[1]), nil
}

// modulePublicationPatterns returns the paths of the module_publication case in
// relevant-changes.sh that make the CI publication check run.
func modulePublicationPatterns(content string) ([]string, error) {
	_, category, ok := strings.Cut(content, "\n    module_publication)\n")
	if !ok {
		return nil, fmt.Errorf("no module_publication category")
	}
	_, body, ok := strings.Cut(category, "\n      case \"$1\" in\n")
	if !ok {
		return nil, fmt.Errorf("no case statement in module_publication")
	}
	// The patterns end at the first ")": a long list may wrap with a backslash.
	patterns, _, ok := strings.Cut(strings.ReplaceAll(body, "\\\n", ""), ")")
	if !ok {
		return nil, fmt.Errorf("unterminated case pattern in module_publication")
	}
	var paths []string
	for pattern := range strings.SplitSeq(patterns, "|") {
		paths = append(paths, strings.TrimSpace(pattern))
	}
	return paths, nil
}

func readRepoFile(t *testing.T, repo, file string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(file)))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	return string(data)
}

func TestServerkitModuleIsRegistered(t *testing.T) {
	repo := repoRoot(t)
	for _, row := range serverkitRegistrations() {
		t.Run(row.name, func(t *testing.T) {
			present, err := row.present(readRepoFile(t, repo, row.file))
			if err != nil {
				t.Fatalf("parse %s: %v", row.file, err)
			}
			if !present {
				t.Fatalf("%s does not list the serverkit module (%s)", row.file, row.name)
			}
		})
	}
}

// TestServerkitModuleRegistrationRejectsAMissingRow plants each missing entry.
func TestServerkitModuleRegistrationRejectsAMissingRow(t *testing.T) {
	repo := repoRoot(t)
	for _, row := range serverkitRegistrations() {
		t.Run(row.name, func(t *testing.T) {
			content := readRepoFile(t, repo, row.file)
			dropped := row.drop(content)
			if dropped == content {
				t.Fatalf("the planted violation did not change %s", row.file)
			}
			present, err := row.present(dropped)
			if err != nil {
				t.Fatalf("parse %s without the entry: %v", row.file, err)
			}
			if present {
				t.Fatalf("%s without its serverkit entry still passes (%s)", row.file, row.name)
			}
		})
	}
}

// importableSuffix reports why the package suffix, which IMPORTS lists for a
// module checked out at dir, cannot be imported by a module outside it: the
// public proof would fail only after the tag is created. The suffix is empty
// (the module's root package) or a clean path starting with "/", outside
// internal/ and testdata/, naming a non-main package built by default.
func importableSuffix(dir, suffix string) error {
	if suffix != "" && (!strings.HasPrefix(suffix, "/") || path.Clean(suffix) != suffix) {
		return fmt.Errorf("%q is not empty or a clean path starting with /", suffix)
	}
	for _, segment := range strings.Split(suffix, "/") {
		switch segment {
		case "..", "internal", "testdata":
			return fmt.Errorf("%q has a %s segment an outside module cannot import", suffix, segment)
		}
	}
	pkg, err := build.Default.ImportDir(filepath.Join(dir, filepath.FromSlash(suffix)), 0)
	if err != nil {
		return fmt.Errorf("%q is not a Go package that builds by default: %w", suffix, err)
	}
	if len(pkg.GoFiles)+len(pkg.CgoFiles) == 0 {
		return fmt.Errorf("%q has no non-test Go files built by default", suffix)
	}
	if pkg.Name == "main" {
		return fmt.Errorf("%q is package main, which cannot be imported", suffix)
	}
	return nil
}

// TestServerkitPublicationImportsExist checks that the public proof imports real,
// importable packages of the module.
func TestServerkitPublicationImportsExist(t *testing.T) {
	repo := repoRoot(t)
	suffixes, err := serverkitImports(readRepoFile(t, repo, ".github/scripts/module-publication.py"))
	if err != nil {
		t.Fatal(err)
	}
	if len(suffixes) == 0 {
		t.Fatal("IMPORTS lists no package for the serverkit module")
	}
	for _, suffix := range suffixes {
		if err := importableSuffix(filepath.Join(repo, "serverkit"), suffix); err != nil {
			t.Errorf("IMPORTS lists serverkit%s: %v", suffix, err)
		}
	}
}

// TestImportableSuffixRejectsUnimportablePackages plants each way a listed
// package fails the public proof.
func TestImportableSuffixRejectsUnimportablePackages(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"server/server.go":         "package server\n",
		"cmd/main.go":              "package main\n",
		"tests/only_test.go":       "package tests\n",
		"excluded/excluded.go":     "//go:build ignore\n\npackage excluded\n",
		"hidden/_hidden.go":        "package hidden\n",
		"internal/inner/inner.go":  "package inner\n",
		"testdata/sample/other.go": "package sample\n",
	}
	for name, content := range files {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := importableSuffix(dir, "/server"); err != nil {
		t.Fatalf("a plain package is rejected: %v", err)
	}
	for _, suffix := range []string{
		"server",
		"/server/",
		"/../server",
		"/../engine/agent",
		"/internal/inner",
		"/testdata/sample",
		"/cmd",
		"/tests",
		"/excluded",
		"/hidden",
		"/missing",
		"",
	} {
		t.Run(suffix, func(t *testing.T) {
			if err := importableSuffix(dir, suffix); err == nil {
				t.Fatalf("%q is accepted", suffix)
			}
		})
	}
}
