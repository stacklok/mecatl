package server

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
)

func TestSDKTypescriptLocal_Scenario9_ReadyDocSchemaParity(t *testing.T) {
	t.Parallel()

	paths := sdkTypescriptLocalParityPaths(t)
	typescript := readParitySource(t, paths.spawnSource)
	typedFields := parseTypescriptStringManifest(
		t,
		paths.spawnSource,
		"// BEGIN MECATL_READY_DOCUMENT_FIELDS",
		"// END MECATL_READY_DOCUMENT_FIELDS",
		regexp.MustCompile(`^[a-z][a-z0-9_]*$`),
	)
	interfaceFields := typescriptInterfaceFields(t, typescript, "ReadyDocument")
	assertParitySets(t, "TypeScript ready-document manifest/interface", typedFields, interfaceFields)

	daemonHosting := readParitySource(t, paths.daemonHostingSource)
	readyDocBody := sourceBetween(t, daemonHosting, "type readyDoc struct {", "\n}")
	wireFields := sourceCaptureSet(
		t,
		readyDocBody,
		regexp.MustCompile("`json:\"([a-z][a-z0-9_]*)(?:,omitempty)?\"`"),
		"readyDoc JSON fields",
	)
	assertParitySets(t, "Go/TypeScript ready-document fields", wireFields, typedFields)

	typedSchema := singleSourceValue(
		t,
		typescript,
		regexp.MustCompile(`(?m)^const READY_SCHEMA = "([^"]+)";$`),
		"TypeScript ready-document schema",
	)
	wireSchema := singleSourceValue(
		t,
		daemonHosting,
		regexp.MustCompile(`(?m)^const readyDocSchema = "([^"]+)"$`),
		"Go ready-document schema",
	)
	if typedSchema != wireSchema {
		t.Fatalf("Go/TypeScript ready-document schema drift: TypeScript=%q Go=%q", typedSchema, wireSchema)
	}
}

func TestSDKTypescriptLocal_Scenario9_ClientMCPFeatureIdParity(t *testing.T) {
	t.Parallel()

	typescript := readParitySource(t, sdkTypescriptLocalParityPaths(t).spawnSource)
	typed := singleSourceValue(
		t,
		typescript,
		regexp.MustCompile(`(?m)^const CLIENT_MCP_ON_CREATE_FEATURE = "([a-z0-9_]+)";$`),
		"TypeScript client-MCP feature",
	)
	if typed != FeatureMCPServersOnCreate {
		t.Fatalf("Go/TypeScript client-MCP feature drift: TypeScript=%q Go=%q", typed, FeatureMCPServersOnCreate)
	}
}

func TestSDKTypescriptLocal_Scenario9_McpServerSpecFieldParity(t *testing.T) {
	t.Parallel()

	paths := sdkTypescriptLocalParityPaths(t)
	typed := parseTypescriptStringManifest(
		t,
		paths.toolSource,
		"// BEGIN MECATL_MCP_SERVER_SPEC_FIELDS",
		"// END MECATL_MCP_SERVER_SPEC_FIELDS",
		regexp.MustCompile(`^[a-z][a-z0-9_]*$`),
	)
	interfaceFields := typescriptInterfaceFields(
		t,
		readParitySource(t, paths.clientSource),
		"SessionMcpServer",
	)
	assertParitySets(t, "TypeScript MCP-server manifest/interface", typed, interfaceFields)

	descriptorFields := (&mecatlv1.McpServerSpec{}).ProtoReflect().Descriptor().Fields()
	wire := make(map[string]struct{}, descriptorFields.Len())
	for i := range descriptorFields.Len() {
		name := string(descriptorFields.Get(i).Name())
		if _, duplicate := wire[name]; duplicate {
			t.Fatalf("duplicate McpServerSpec field %q", name)
		}
		wire[name] = struct{}{}
	}
	assertParitySets(t, "Go/TypeScript McpServerSpec fields", wire, typed)
}

func TestSDKTypescriptLocal_Scenario9_SpawnFlagParity(t *testing.T) {
	t.Parallel()

	paths := sdkTypescriptLocalParityPaths(t)
	spawnSource := readParitySource(t, paths.spawnSource)
	spawnFlagManifest := sourceBetween(
		t,
		spawnSource,
		"// BEGIN MECATL_SPAWN_FLAGS",
		"// END MECATL_SPAWN_FLAGS",
	)
	typed := sourceCaptureSet(
		t,
		spawnFlagManifest,
		regexp.MustCompile(`"(--[a-z0-9-]+)"`),
		"TypeScript spawn flags",
	)

	mainSource := readParitySource(t, paths.mecatedMainSource)
	serveFlagSource := sourceBetween(t, mainSource, "func parseFlagsModeOut(", "\n}")
	serveFlagNames := sourceCaptureSet(
		t,
		serveFlagSource,
		regexp.MustCompile(`fs\.[A-Za-z0-9]*Var\(\s*[^,\n]+,\s*"([a-z0-9-]+)"`),
		"mecated serve flags",
	)
	serveFlags := make(map[string]struct{}, len(serveFlagNames))
	for name := range serveFlagNames {
		serveFlags["--"+name] = struct{}{}
	}
	if missing := setDifference(typed, serveFlags); len(missing) != 0 {
		t.Fatalf("TypeScript spawn uses flags mecated serve does not define: %v", missing)
	}

	if _, enabled := typed["--lifetime-pipe-fd"]; enabled {
		lifetimeSource := readParitySource(t, paths.lifetimeFDSource)
		checkBody := sourceBetween(t, lifetimeSource, "func checkLifetimePipeFD(fd int) error {", "\n}")
		if !strings.Contains(checkBody, "case syscall.S_IFSOCK:") ||
			!strings.Contains(checkBody, "return checkLifetimeSocketpairFD(fd)") {
			t.Fatal("TypeScript passes Node/Bun's socketpair-backed lifetime pipe, but checkLifetimePipeFD no longer admits and validates S_IFSOCK")
		}
	}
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

func typescriptInterfaceFields(t *testing.T, source, name string) map[string]struct{} {
	t.Helper()
	body := sourceBetween(t, source, "interface "+name+" {", "\n}")
	return sourceCaptureSet(
		t,
		body,
		regexp.MustCompile(`(?m)^\s*(?:readonly\s+)?([A-Za-z_][A-Za-z0-9_]*)(?:\?)?:`),
		"TypeScript interface "+name+" fields",
	)
}
