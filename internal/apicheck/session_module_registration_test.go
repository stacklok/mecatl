package apicheck

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

// The session module is published by the bounded module workflow (#3197). The
// workspace, the Taskfile, the publication helper and its workflow, and the CI
// change classifier each list it; a missing entry leaves the module out of the
// builds, out of a publication run or out of the CI publication check, with no
// error naming the gap. These checks name each registration and fail when one
// is missing (#3197, acceptance criterion 2).

// sessionRegistration is one place that must list the session module.
type sessionRegistration struct {
	name string
	file string
	// present reports whether content lists the session module.
	present func(content string) (bool, error)
	// drop removes the entry from content, as a planted violation for present.
	drop func(content string) string
}

var (
	pythonTupleOrder  = regexp.MustCompile(`(?s)\nORDER = \((.*?)\n\)`)
	pythonImports     = regexp.MustCompile(`(?s)\nIMPORTS = \{(.*?)\n\}`)
	pythonSessionLine = regexp.MustCompile(`(?m)^\s*"session": \((.*)\),\s*$`)
	pythonString      = regexp.MustCompile(`"([^"]*)"`)
)

func sessionRegistrations() []sessionRegistration {
	return []sessionRegistration{
		{
			name:    "go.work use",
			file:    "go.work",
			present: func(content string) (bool, error) { return slices.Contains(goWorkUses(content), "./session"), nil },
			drop:    func(content string) string { return strings.Replace(content, "use ./session\n", "", 1) },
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
				return slices.Contains(taskfile.Vars.GoModules, "session"), nil
			},
			drop: func(content string) string { return replaceAfter(content, "\n  GO_MODULES:\n", "    - session\n", "") },
		},
		{
			name: "module-publication.py ORDER",
			file: ".github/scripts/module-publication.py",
			present: func(content string) (bool, error) {
				block := pythonTupleOrder.FindStringSubmatch(content)
				if block == nil {
					return false, fmt.Errorf("no ORDER tuple")
				}
				return slices.Contains(pythonStrings(block[1]), "session"), nil
			},
			drop: func(content string) string { return replaceAfter(content, "\nORDER = (", `"session",`, "") },
		},
		{
			name: "module-publication.py IMPORTS",
			file: ".github/scripts/module-publication.py",
			present: func(content string) (bool, error) {
				suffixes, err := sessionImports(content)
				return slices.Contains(suffixes, "/server"), err
			},
			drop: func(content string) string {
				return replaceAfter(content, "\nIMPORTS = {", `"session": ("/server",),`, "")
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
				job, ok := workflow.Jobs["session"]
				return ok && job.Uses == "./.github/workflows/publish-module.yml" && job.With["module"] == "session", nil
			},
			drop: func(content string) string {
				return strings.Replace(content, "      module: session\n", "      module: adapters\n", 1)
			},
		},
		{
			name: "relevant-changes.sh module_publication",
			file: ".github/scripts/relevant-changes.sh",
			present: func(content string) (bool, error) {
				patterns, err := modulePublicationPatterns(content)
				return slices.Contains(patterns, "session/go.mod") && slices.Contains(patterns, "session/go.sum"), err
			},
			drop: func(content string) string { return strings.Replace(content, "|session/go.mod|session/go.sum", "", 1) },
		},
	}
}

// goWorkUses returns the directories of the use directives in a go.work file.
func goWorkUses(content string) []string {
	var uses []string
	block := false
	for line := range strings.SplitSeq(content, "\n") {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 0:
		case block && fields[0] == ")":
			block = false
		case block:
			uses = append(uses, fields[0])
		case fields[0] == "use" && len(fields) == 2 && fields[1] == "(":
			block = true
		case fields[0] == "use" && len(fields) == 2:
			uses = append(uses, fields[1])
		}
	}
	return uses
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

func pythonStrings(source string) []string {
	var values []string
	for _, match := range pythonString.FindAllStringSubmatch(source, -1) {
		values = append(values, match[1])
	}
	return values
}

// sessionImports returns the package suffixes IMPORTS lists for the session
// module, the packages the public proof compiles from the published tag.
func sessionImports(content string) ([]string, error) {
	block := pythonImports.FindStringSubmatch(content)
	if block == nil {
		return nil, fmt.Errorf("no IMPORTS mapping")
	}
	entry := pythonSessionLine.FindStringSubmatch(block[1])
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
	line, _, _ := strings.Cut(body, "\n")
	line = strings.TrimSuffix(strings.TrimSpace(line), ")")
	return strings.Split(line, "|"), nil
}

func readRepoFile(t *testing.T, repo, file string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(file)))
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	return string(data)
}

func TestSessionModuleIsRegistered(t *testing.T) {
	repo := repoRoot(t)
	for _, row := range sessionRegistrations() {
		t.Run(row.name, func(t *testing.T) {
			present, err := row.present(readRepoFile(t, repo, row.file))
			if err != nil {
				t.Fatalf("parse %s: %v", row.file, err)
			}
			if !present {
				t.Fatalf("%s does not list the session module (%s)", row.file, row.name)
			}
		})
	}
}

// TestSessionModuleRegistrationRejectsAMissingRow plants each missing entry.
func TestSessionModuleRegistrationRejectsAMissingRow(t *testing.T) {
	repo := repoRoot(t)
	for _, row := range sessionRegistrations() {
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
				t.Fatalf("%s without its session entry still passes (%s)", row.file, row.name)
			}
		})
	}
}

// TestSessionPublicationImportsExist checks that the public proof imports real,
// importable packages of the module: a listed package that is missing, or under
// an internal/ directory, fails the proof only after the tag is created.
func TestSessionPublicationImportsExist(t *testing.T) {
	repo := repoRoot(t)
	suffixes, err := sessionImports(readRepoFile(t, repo, ".github/scripts/module-publication.py"))
	if err != nil {
		t.Fatal(err)
	}
	if len(suffixes) == 0 {
		t.Fatal("IMPORTS lists no package for the session module")
	}
	for _, suffix := range suffixes {
		dir := filepath.Join(repo, "session", filepath.FromSlash(strings.TrimPrefix(suffix, "/")))
		if slices.Contains(strings.Split(filepath.ToSlash(suffix), "/"), "internal") {
			t.Errorf("IMPORTS lists session%s, under an internal/ directory an outside module cannot import", suffix)
			continue
		}
		matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(matches, func(path string) bool { return !strings.HasSuffix(path, "_test.go") }) {
			t.Errorf("IMPORTS lists session%s, which has no Go package in %s", suffix, dir)
		}
	}
}
