package dtogen

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Generate validates and renders a complete artifact before replacing it atomically.
// It refuses symlink/nonregular and unmarked output files, and never executes owner
// code. Concurrent generation or editing of the same artifact is unsupported.
func Generate(ctx context.Context, config LoadConfig) error {
	artifacts, err := renderTargets(ctx, []LoadConfig{config}, loadEnvironment(config.Env))
	if err != nil {
		return err
	}
	for _, artifact := range artifacts {
		if err := writeArtifact(artifact.path, artifact.data); err != nil {
			return err
		}
	}
	return nil
}

// --- Package-internal caller surface ---

// artifact is fully rendered source, ordered after its prerequisites.
type artifact struct {
	path string
	data []byte
}

// renderTargets validates the complete selected closure before installation. All
// output bodies are type checked through load-only overlays; owner code never runs.
// env is the resolved run environment; see loadTargets.
func renderTargets(ctx context.Context, targets []LoadConfig, env []string) ([]artifact, error) {
	loads, err := loadTargets(ctx, targets, env)
	if err != nil {
		return nil, err
	}
	var artifacts []artifact
	overlay := map[string][]byte{}
	for _, loaded := range loads {
		for _, owner := range append(loaded.Prerequisites, loaded) {
			if _, ok := overlay[owner.Output]; ok {
				continue
			}
			data, err := render(owner)
			if err != nil {
				return nil, err
			}
			overlay[owner.Output] = data
			artifacts = append(artifacts, artifact{owner.Output, data})
		}
	}
	if err := typecheckArtifacts(ctx, artifacts, overlay, env); err != nil {
		return nil, err
	}
	return artifacts, nil
}

// writeArtifact atomically installs a completely rendered owner artifact.
func writeArtifact(output string, data []byte) error {
	prior, err := readOutput(output)
	if err != nil {
		return err
	}
	if bytes.Equal(prior, data) {
		return nil
	}
	file, err := os.CreateTemp(filepath.Dir(output), ".dtogen-*.go")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if err = file.Chmod(0o644); err == nil {
		_, err = file.Write(data)
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), output)
}

// readOutput refuses nonregular or handwritten output. Nil means missing output.
func readOutput(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("output must be a regular file, not a symlink: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if marker := strings.SplitN(string(data), "\n", 2)[0]; marker != GeneratedMarker {
		return nil, fmt.Errorf("refusing unmarked output: %s", path)
	}
	return data, nil
}

// moduleGroups groups absolute package dirs by moduleRoot, in first-appearance
// order, without duplicate dirs.
func moduleGroups(dirs []string) ([]string, map[string][]string) {
	var modules []string
	groups := map[string][]string{}
	for _, dir := range dirs {
		module := moduleRoot(dir)
		if _, ok := groups[module]; !ok {
			modules = append(modules, module)
		}
		if !slices.Contains(groups[module], dir) {
			groups[module] = append(groups[module], dir)
		}
	}
	return modules, groups
}

// modulePatterns returns go list patterns, relative to module, selecting dirs.
func modulePatterns(module string, dirs []string) []string {
	patterns := make([]string, len(dirs))
	for i, dir := range dirs {
		patterns[i] = "."
		if rel, err := filepath.Rel(module, dir); err == nil && rel != "." {
			patterns[i] = "./" + filepath.ToSlash(rel)
		}
	}
	return patterns
}

// loadByModule calls load once per module containing dirs, with cfg.Dir set to
// the module root, and returns the requested packages keyed by directory. Every
// dir must be loaded.
func loadByModule(
	cfg packages.Config,
	dirs []string,
	load func(*packages.Config, []string) ([]*packages.Package, error),
) (map[string]*packages.Package, error) {
	modules, groups := moduleGroups(dirs)
	loaded := map[string]*packages.Package{}
	for _, module := range modules {
		cfg.Dir = module
		pkgs, err := load(&cfg, modulePatterns(module, groups[module]))
		if err != nil {
			return nil, err
		}
		for _, pkg := range pkgs {
			loaded[pkg.Dir] = pkg
		}
	}
	for _, dir := range dirs {
		if loaded[dir] == nil {
			return nil, fmt.Errorf("package %s not loaded", dir)
		}
	}
	return loaded, nil
}

// --- File-private helpers ---

// moduleRoot returns the nearest directory containing go.mod, or dir itself.
func moduleRoot(dir string) string {
	for p := dir; ; p = filepath.Dir(p) {
		if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
			return p
		}
		if filepath.Dir(p) == p {
			return dir
		}
	}
}

// typecheckArtifacts compiles every artifact package with the Go compiler, once
// per module; go list -export builds export data only and never runs owner code.
func typecheckArtifacts(
	ctx context.Context,
	artifacts []artifact,
	overlay map[string][]byte,
	env []string,
) error {
	dirs := make([]string, len(artifacts))
	for i, artifact := range artifacts {
		dirs[i] = filepath.Dir(artifact.path)
	}
	cfg := packages.Config{
		Context: ctx,
		Env:     env,
		Mode:    packages.NeedName | packages.NeedFiles | packages.NeedImports | packages.NeedDeps | packages.NeedExportFile,
		Overlay: overlay,
	}
	loaded, err := loadByModule(cfg, dirs, func(cfg *packages.Config, patterns []string) ([]*packages.Package, error) {
		pkgs, err := packages.Load(cfg, patterns...)
		if err != nil {
			return nil, fmt.Errorf("typecheck generated outputs in %s: %w", cfg.Dir, err)
		}
		return pkgs, nil
	})
	if err != nil {
		return err
	}
	for _, artifact := range artifacts {
		pkg := loaded[filepath.Dir(artifact.path)]
		if err := loadDiagnostics([]*packages.Package{pkg}); err != nil {
			return fmt.Errorf("typecheck generated output %s: %w", artifact.path, err)
		}
		// go list -e -export leaves importers of a failed compile without export data.
		if pkg.ExportFile == "" {
			return fmt.Errorf("typecheck generated output %s: package did not compile", artifact.path)
		}
	}
	return nil
}

// render validates the entire schema and formats complete source before any write.
// Freshness uses the same path as generation without creating temporary files.
func render(loaded *Loaded) ([]byte, error) {
	s, err := buildSchema(loaded)
	if err != nil {
		return nil, err
	}
	return emit(s)
}
