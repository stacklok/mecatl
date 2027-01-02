package credentialbackend

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMode(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want Mode
	}{
		{"auto", ModeAuto},
		{"keyring", ModeKeyring},
		{"file", ModeFile},
	} {
		got, err := ParseMode(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("ParseMode(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
		}
	}
	for _, raw := range []string{"", "AUTO", "bogus", " file "} {
		if got, err := ParseMode(raw); err == nil || got != "" {
			t.Errorf("ParseMode(%q) = (%q, %v), want error", raw, got, err)
		}
	}
}

func TestConfigValidate(t *testing.T) {
	if err := testConfig(nil).Validate(); err != nil {
		t.Fatal(err)
	}
	if err := chatgptConfig(nil).Validate(); err != nil {
		t.Fatal(err)
	}
	defaultDir := testConfig(nil)
	defaultDir.PlainDir = ""
	if err := defaultDir.Validate(); err != nil || defaultDir.plainDir() != "clientauth-plaintext" {
		t.Fatalf("default PlainDir: %q %v", defaultDir.plainDir(), err)
	}
	for name, mutate := range map[string]func(*Config){
		"missing ErrorPrefix":          func(c *Config) { c.ErrorPrefix = "" },
		"missing Namespace":            func(c *Config) { c.Namespace = "" },
		"missing KeyringService":       func(c *Config) { c.KeyringService = "" },
		"missing KeyringAccountPrefix": func(c *Config) { c.KeyringAccountPrefix = "" },
		"missing KeyringAccountDomain": func(c *Config) { c.KeyringAccountDomain = "" },
		"missing MarkerFile":           func(c *Config) { c.MarkerFile = "" },
		"missing LockFile":             func(c *Config) { c.LockFile = "" },
		"missing TempPrefix":           func(c *Config) { c.TempPrefix = "" },
		"marker separator":             func(c *Config) { c.MarkerFile = "dir/marker.json" },
		"marker traversal":             func(c *Config) { c.MarkerFile = "../marker.json" },
		"lock dotdot":                  func(c *Config) { c.LockFile = ".." },
		"lock dot":                     func(c *Config) { c.LockFile = "." },
		"temp backslash":               func(c *Config) { c.TempPrefix = `a\b-*` },
		"plain traversal":              func(c *Config) { c.PlainDir = "../plain" },
		"plain separator":              func(c *Config) { c.PlainDir = "a/b" },
		"marker NUL":                   func(c *Config) { c.MarkerFile = "m\x00" },
		"marker equals lock":           func(c *Config) { c.LockFile = c.MarkerFile },
		"temp equals marker":           func(c *Config) { c.TempPrefix = c.MarkerFile },
		"plain equals lock":            func(c *Config) { c.PlainDir = c.LockFile },
		"default plain collides":       func(c *Config) { c.PlainDir = ""; c.MarkerFile = "clientauth-plaintext" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig(nil)
			mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatal("invalid config accepted")
			}
			root := filepath.Join(t.TempDir(), "root")
			if _, err := NewKeyringProvider(root, cfg); err == nil {
				t.Fatal("provider accepted invalid config")
			}
			if _, err := OpenStore(t.Context(), root, fakeKeys{key: bytesOf(1)}, cfg); err == nil {
				t.Fatal("OpenStore accepted invalid config")
			}
		})
	}
}

func TestNoInitFunctions(t *testing.T) {
	for _, dir := range []string{".", "../clientauth"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("no Go files in %s", dir)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range parsed.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "init" {
					t.Errorf("%s declares init; helper registration must be explicit via MaybeRunHelper", file)
				}
			}
		}
	}
}
