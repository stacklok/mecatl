package serverintegration

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/toolkit"
)

func TestSDKTypescriptLocal_Scenario9_ClientServerNameGrammarParity(t *testing.T) {
	t.Parallel()

	paths := sdkTypescriptLocalParityPaths(t)
	typescript := readParitySource(t, paths.toolSource)
	rules := sourceBetween(
		t,
		typescript,
		"// BEGIN MECATL_CLIENT_SERVER_NAME_RULES",
		"// END MECATL_CLIENT_SERVER_NAME_RULES",
	)
	typedClass := singleSourceValue(
		t,
		rules,
		regexp.MustCompile(`(?m)^export const CLIENT_SERVER_NAME_PATTERN = /\^\[([^]]+)\]\+\$/;$`),
		"TypeScript client-server name pattern",
	)
	typedRunes := regexpASCIISet(t, "^["+typedClass+"]$", "TypeScript client-server name pattern")

	clientMCPSource := readParitySource(t, paths.clientMCPSource)
	goBody := sourceBetween(t, clientMCPSource, "func clientServerNameRune(r rune) bool {", "\n}")
	wireRunes := goRunePredicateASCIISet(t, goBody)
	assertParitySets(t, "Go/TypeScript client-server name grammar", wireRunes, typedRunes)

	typedNameLen := typescriptIntConstant(t, rules, "MAX_CLIENT_SERVER_NAME_LEN")
	if typedNameLen != mcp.MaxClientServerNameLen {
		t.Fatalf("Go/TypeScript client-server name length drift: TypeScript=%d Go=%d", typedNameLen, mcp.MaxClientServerNameLen)
	}
	typedServerCount := typescriptIntConstant(t, rules, "MAX_CLIENT_SERVERS")
	if typedServerCount != mcp.MaxClientServers {
		t.Fatalf("Go/TypeScript client-server count drift: TypeScript=%d Go=%d", typedServerCount, mcp.MaxClientServers)
	}
}

func TestSDKTypescriptLocal_Scenario9_ToolOutputCapParity(t *testing.T) {
	t.Parallel()

	toolHostSource := readParitySource(t, sdkTypescriptLocalParityPaths(t).toolHostSource)
	manifest := sourceBetween(
		t,
		toolHostSource,
		"// BEGIN MECATL_TOOL_OUTPUT_CAP",
		"// END MECATL_TOOL_OUTPUT_CAP",
	)
	typed := typescriptIntConstant(t, manifest, "TOOLKIT_MAX_OUTPUT_BYTES")
	if typed != toolkit.MaxOutputBytes {
		t.Fatalf("Go/TypeScript tool-output cap drift: TypeScript=%d Go=%d", typed, toolkit.MaxOutputBytes)
	}
}

func regexpASCIISet(t *testing.T, expression, label string) map[string]struct{} {
	t.Helper()
	pattern, err := regexp.Compile(expression)
	if err != nil {
		t.Fatalf("compile %s %q: %v", label, expression, err)
	}
	values := make(map[string]struct{})
	for value := rune(0); value < 128; value++ {
		if pattern.MatchString(string(value)) {
			values[string(value)] = struct{}{}
		}
	}
	return values
}

func goRunePredicateASCIISet(t *testing.T, body string) map[string]struct{} {
	t.Helper()
	expression := singleSourceValue(
		t,
		body,
		regexp.MustCompile(`(?m)^\s*return (.+)$`),
		"clientServerNameRune return expression",
	)
	rangePattern := regexp.MustCompile(`r >= ('(?:[^'\\]|\\.)+') && r <= ('(?:[^'\\]|\\.)+')`)
	singlePattern := regexp.MustCompile(`r == ('(?:[^'\\]|\\.)+')`)
	values := make(map[string]struct{})
	for _, match := range rangePattern.FindAllStringSubmatch(expression, -1) {
		first := goRuneLiteral(t, match[1])
		last := goRuneLiteral(t, match[2])
		if first > last || first < 0 || last >= 128 {
			t.Fatalf("clientServerNameRune contains unsupported range %s..%s", match[1], match[2])
		}
		for value := first; value <= last; value++ {
			values[string(value)] = struct{}{}
		}
	}
	for _, match := range singlePattern.FindAllStringSubmatch(expression, -1) {
		value := goRuneLiteral(t, match[1])
		if value < 0 || value >= 128 {
			t.Fatalf("clientServerNameRune contains unsupported non-ASCII literal %s", match[1])
		}
		values[string(value)] = struct{}{}
	}
	remainder := rangePattern.ReplaceAllString(expression, "")
	remainder = singlePattern.ReplaceAllString(remainder, "")
	remainder = strings.ReplaceAll(remainder, "||", "")
	remainder = strings.TrimSpace(remainder)
	if remainder != "" {
		t.Fatalf("clientServerNameRune uses an unparsed predicate %q", remainder)
	}
	if len(values) == 0 {
		t.Fatal("clientServerNameRune permits no parsed ASCII runes")
	}
	return values
}

func goRuneLiteral(t *testing.T, literal string) rune {
	t.Helper()
	value, _, tail, err := strconv.UnquoteChar(literal[1:len(literal)-1], '\'')
	if err != nil || tail != "" {
		t.Fatalf("parse Go rune literal %q: %v", literal, err)
	}
	return value
}

type localParityPaths struct {
	clientMCPSource     string
	clientSource        string
	daemonHostingSource string
	lifetimeFDSource    string
	mecatedMainSource   string
	spawnSource         string
	toolHostSource      string
	toolSource          string
}

func sdkTypescriptLocalParityPaths(t *testing.T) localParityPaths {
	t.Helper()
	root := repoRoot(t)
	return localParityPaths{
		clientMCPSource:     filepath.Join(root, "internal", "adapter", "mcp", "clientmcp.go"),
		clientSource:        filepath.Join(root, "sdk", "typescript", "src", "client.ts"),
		daemonHostingSource: filepath.Join(root, "cmd", "mecated", "daemonhosting.go"),
		lifetimeFDSource:    filepath.Join(root, "cmd", "mecated", "lifetimefd_unix.go"),
		mecatedMainSource:   filepath.Join(root, "cmd", "mecated", "main.go"),
		spawnSource:         filepath.Join(root, "sdk", "typescript", "src", "spawn.ts"),
		toolHostSource:      filepath.Join(root, "sdk", "typescript", "src", "tool-host.ts"),
		toolSource:          filepath.Join(root, "sdk", "typescript", "src", "tool.ts"),
	}
}

func typescriptIntConstant(t *testing.T, source, name string) int {
	t.Helper()
	pattern := regexp.MustCompile(fmt.Sprintf(`(?m)^export const %s = ([0-9][0-9_]*);$`, regexp.QuoteMeta(name)))
	raw := singleSourceValue(t, source, pattern, "TypeScript integer constant "+name)
	value, err := strconv.Atoi(strings.ReplaceAll(raw, "_", ""))
	if err != nil {
		t.Fatalf("parse TypeScript integer constant %s=%q: %v", name, raw, err)
	}
	return value
}
