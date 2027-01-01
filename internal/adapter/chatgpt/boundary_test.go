package chatgpt

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestChatGPTIsAdjunctOnly keeps production code free of engine, provider,
// server, composition, process, and logging dependencies, mirroring the
// internal-adapter-chatgpt depguard rule.
func TestChatGPTIsAdjunctOnly(t *testing.T) {
	forbidden := []string{
		"github.com/stacklok/mecatl/engine",
		"github.com/stacklok/mecatl/provider",
		"github.com/stacklok/mecatl/serverkit",
		"github.com/stacklok/mecatl/internal/app",
		"github.com/stacklok/mecatl/internal/cliconfig",
		"github.com/openai/openai-go",
		"os/exec",
		"log",
	}
	allowed := []string{
		"github.com/gofrs/flock",
		"github.com/golang-jwt/jwt/v5",
		"github.com/stacklok/mecatl/internal/adapter/credentialbackend",
		"github.com/stacklok/mecatl/internal/adapter/credentialstore",
		"github.com/stacklok/mecatl/internal/adapter/modeltext",
		"github.com/stacklok/mecatl/mcp/oauthlogin",
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		checked++
		parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		slogName := ""
		for _, spec := range parsed.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range forbidden {
				// log is exact so log/slog falls to checkSlogUse.
				if path == f || (f != "log" && strings.HasPrefix(path, f+"/")) {
					t.Errorf("%s imports forbidden %q", file, path)
				}
			}
			stdlib := !strings.Contains(strings.SplitN(path, "/", 2)[0], ".")
			if !stdlib && !slices.Contains(allowed, path) {
				t.Errorf("%s imports unlisted %q", file, path)
			}
			if path == "log/slog" {
				slogName = "slog"
				if spec.Name != nil {
					slogName = spec.Name.Name
				}
				if slogName == "_" || slogName == "." {
					t.Errorf("%s imports log/slog as %q", file, slogName)
				}
			}
		}
		if slogName != "" {
			checkSlogUse(t, file, parsed, slogName)
		}
	}
	if checked == 0 {
		t.Fatal("no production files checked")
	}
}

// checkSlogUse permits log/slog only to build redacted values inside
// LogValue methods, plus the slog.LogValuer interface assertion; nothing may
// emit logs or reach a logger.
func checkSlogUse(t *testing.T, file string, f *ast.File, name string) {
	t.Helper()
	inLogValue := []string{"Value", "GroupValue", "Attr", "String", "Bool", "Time", "Int", "Int64"}
	isLogValue := func(fn *ast.FuncDecl) bool {
		return fn.Recv != nil && fn.Name.Name == "LogValue"
	}
	visit := func(root ast.Node, permitted []string) {
		ast.Inspect(root, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == name && !slices.Contains(permitted, sel.Sel.Name) {
				t.Errorf("%s uses %s.%s outside the LogValue redaction allowance", file, name, sel.Sel.Name)
			}
			return true
		})
	}
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if isLogValue(d) {
				visit(d, inLogValue)
			} else {
				visit(d, nil)
			}
		case *ast.GenDecl:
			if d.Tok == token.IMPORT {
				continue
			}
			visit(d, []string{"LogValuer"})
		}
	}
}
