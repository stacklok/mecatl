package mcpbroker

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolHiveImportsStayBehindApprovedAdapterLeaves(t *testing.T) {
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"internal/adapter/mcp/source/toolhive.go": true,
		"cmd/mecatequi/toolhive_links.go":         true,
		"cmd/mecated/toolhive_links.go":           true,
		"cmd/mecatui/toolhive_links.go":           true,
		// The argument hash is the vMCP's own (callbinding.ArgumentsSHA256).
		"internal/adapter/mcpbroker/argumenthash.go":                true,
		"internal/adapter/mcpbroker/authenticated_discovery.go":     true,
		"internal/adapter/mcpbroker/toolhive_construction.go":       true,
		"internal/adapter/mcpbroker/toolhive_credential_custody.go": true,
		"internal/adapter/mcpbroker/sealedauthstorage/storage.go":   true,
		"internal/adapter/mcpbroker/toolhive_process.go":            true,
		"internal/adapter/mcpbroker/toolhive_protected_storage.go":  true,
		// Test fixture: the sign-in client and store AS-2's tests build it
		// with (#2533).
		"internal/adapter/mcpbroker/mcpbrokertest/as2signin/as2signin.go": true,
		"internal/adapter/toolhivellm/tokensource.go":                     true,
		// RFC 9728 protected-resource discovery (#1055), a separate ToolHive
		// import leaf unrelated to the MCP broker's own construction/discovery.
		"cmd/mecatui/resource_discovery.go":           true,
		"internal/adapter/resourceurl/resourceurl.go": true,
		// AS-1, hosted on ToolHive's embedded authorization server (#2490).
		"internal/identitybroker/adapter/as1server/as1server.go": true,
		// The identity broker's delegate client at AS-1 (#2607).
		"internal/identitybroker/adapter/as1server/delegate.go": true,
		// AS-1's actor-token validator, which implements ToolHive's
		// interface with the broker's CredentialVerifier (#2654).
		"internal/identitybroker/adapter/as1server/actorvalidator.go": true,
	}
	const toolHiveModule = "github.com/stacklok/toolhive"
	if err := filepath.WalkDir(root, func(sourcePath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if entry.Name() == ".git" || entry.Name() == ".scratch" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(sourcePath, ".go") || strings.HasSuffix(sourcePath, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), sourcePath, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, imported := range file.Imports {
			importPath := strings.Trim(imported.Path.Value, `"`)
			if importPath != toolHiveModule && !strings.HasPrefix(importPath, toolHiveModule+"/") {
				continue
			}
			relative, err := filepath.Rel(root, sourcePath)
			if err != nil {
				return err
			}
			relative = filepath.ToSlash(relative)
			if !allowed[relative] {
				t.Errorf("ToolHive import escaped approved adapter leaves: %s imports %s", relative, importPath)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
