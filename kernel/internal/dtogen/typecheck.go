package dtogen

import (
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/gcexportdata"
	"golang.org/x/tools/go/packages"
)

// --- Package-internal caller surface ---

// loadHybrid loads patterns with types read from compiler export data wherever
// it is valid, and source-checks only requested, overlaid, or export-less
// packages plus their importers, so one shared *types.Package instance backs
// each package across the whole graph. Source-checked packages carry Syntax
// parsed with comments; export-loaded packages carry no Syntax.
//
// Strict mode (!allowErrors) fails on any go list, parse, or type diagnostic.
// Bootstrap mode tolerates them, skips function bodies, and still populates
// every package's Types for declaration inspection.
func loadHybrid(cfg *packages.Config, patterns []string, allowErrors bool) ([]*packages.Package, error) {
	pkgs, h, err := newHybridLoader(cfg, patterns, allowErrors)
	if err != nil {
		return nil, err
	}
	for _, pkg := range pkgs {
		if err := h.load(pkg); err != nil {
			return nil, err
		}
	}
	if !allowErrors {
		if err := loadDiagnostics(pkgs); err != nil {
			return nil, err
		}
	}
	return pkgs, nil
}

// bootstrapHybrid is the error-tolerant loadHybrid for view bootstrap. It calls
// visit for each requested package in dependency order, after the package is
// checked; visit may replace the package's cfg.Overlay entries (the same map),
// and the package is re-checked against them before any importer is checked.
func bootstrapHybrid(cfg *packages.Config, patterns []string, visit func(*packages.Package) error) error {
	pkgs, h, err := newHybridLoader(cfg, patterns, true)
	if err != nil {
		return err
	}
	var visitErr error
	for _, root := range pkgs {
		visitDependencies(root, func(pkg *packages.Package) {
			if visitErr != nil || !h.roots[pkg.PkgPath] || h.seen[pkg] {
				return
			}
			if visitErr = h.load(pkg); visitErr != nil {
				return
			}
			if visitErr = visit(pkg); visitErr != nil {
				return
			}
			if visitErr = h.loadAddedImports(cfg, pkg); visitErr != nil {
				return
			}
			h.check(pkg)
			h.imported[pkg.PkgPath] = pkg.Types
		})
	}
	return visitErr
}

// --- File-private state and helpers ---

const hybridLoadMode = packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles | packages.NeedImports |
	packages.NeedDeps | packages.NeedModule | packages.NeedExportFile | packages.NeedTypesSizes

// newHybridLoader lists patterns and prepares, without checking, their graph.
func newHybridLoader(cfg *packages.Config, patterns []string, allowErrors bool) ([]*packages.Package, *hybridLoader, error) {
	c := *cfg
	c.Mode = hybridLoadMode
	pkgs, err := packages.Load(&c, patterns...)
	if err != nil {
		return nil, nil, err
	}
	if !allowErrors {
		if err := loadDiagnostics(pkgs); err != nil {
			return nil, nil, err
		}
	}
	h := &hybridLoader{
		overlay:     c.Overlay,
		allowErrors: allowErrors,
		fset:        token.NewFileSet(),
		imported:    map[string]*types.Package{"unsafe": types.Unsafe},
		roots:       map[string]bool{},
		source:      map[string]bool{},
		seen:        map[*packages.Package]bool{},
	}
	for _, pkg := range pkgs {
		h.roots[pkg.PkgPath] = true
	}
	return pkgs, h, nil
}

// hybridLoader shares one FileSet and one path-keyed package map across a load,
// so export data and go/types resolve every import to the same *types.Package.
type hybridLoader struct {
	overlay     map[string][]byte
	allowErrors bool
	fset        *token.FileSet
	imported    map[string]*types.Package
	roots       map[string]bool
	source      map[string]bool // memoized needsSource, keyed by PkgPath
	seen        map[*packages.Package]bool
}

// load populates pkg after all of its imports, in stable import-path order.
func (h *hybridLoader) load(pkg *packages.Package) error {
	if h.seen[pkg] {
		return nil
	}
	h.seen[pkg] = true
	pkg.Fset = h.fset
	if tpkg := h.imported[pkg.PkgPath]; tpkg != nil {
		// Reuse an already-loaded package across graphs (for example after
		// loadAddedImports) rather than re-reading complete export data.
		pkg.Types = tpkg
		return nil
	}
	paths := make([]string, 0, len(pkg.Imports))
	for path := range pkg.Imports {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		if err := h.load(pkg.Imports[path]); err != nil {
			return err
		}
	}
	switch {
	case h.needsSource(pkg):
		h.check(pkg)
	default:
		if err := h.readExport(pkg); err != nil {
			return err
		}
		if pkg.PkgPath == valueImportPath && hasTrimmedExportPositions(pkg) {
			// -trimpath (via GOFLAGS, GOENV, or BuildFlags) records module-relative
			// filenames in export data, which would defeat verifyPrimitive's source
			// provenance check. Re-check from source before any importer loads so
			// every importer also source-checks against the same *types.Package.
			delete(h.imported, pkg.PkgPath)
			h.source[pkg.PkgPath] = true
			h.check(pkg)
		}
	}
	h.imported[pkg.PkgPath] = pkg.Types
	return nil
}

// needsSource reports whether pkg's export data cannot stand in for its
// source: export-loaded importers of a source-checked package would otherwise
// reference a distinct *types.Package for the same path.
func (h *hybridLoader) needsSource(pkg *packages.Package) bool {
	if pkg.PkgPath == "unsafe" {
		return false
	}
	if source, ok := h.source[pkg.PkgPath]; ok {
		return source
	}
	// Provisional entry: an import cycle (reported by go list, tolerated in
	// bootstrap mode) must not recurse forever.
	h.source[pkg.PkgPath] = false
	source := h.roots[pkg.PkgPath] || pkg.ExportFile == ""
	for _, path := range pkg.CompiledGoFiles {
		if _, ok := h.overlay[path]; ok {
			source = true
		}
	}
	for _, dep := range pkg.Imports {
		if h.needsSource(dep) {
			source = true
		}
	}
	h.source[pkg.PkgPath] = source
	return source
}

// loadAddedImports loads any packages newly imported by pkg's updated overlay
// files so bootstrap re-checking resolves added runtime imports (such as views)
// into the same shared *types.Package graph.
func (h *hybridLoader) loadAddedImports(cfg *packages.Config, pkg *packages.Package) error {
	var missing []string
	for _, path := range pkg.CompiledGoFiles {
		data, ok := h.overlay[path]
		if !ok {
			continue
		}
		file, err := parser.ParseFile(h.fset, path, data, parser.ImportsOnly)
		if err != nil || file == nil {
			continue
		}
		for _, imp := range file.Imports {
			importPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}
			if pkg.Imports[importPath] == nil && h.imported[importPath] == nil && !slices.Contains(missing, importPath) {
				missing = append(missing, importPath)
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	c := *cfg
	c.Mode = hybridLoadMode
	added, err := packages.Load(&c, missing...)
	if err != nil {
		return err
	}
	if pkg.Imports == nil {
		pkg.Imports = map[string]*packages.Package{}
	}
	for _, dep := range added {
		if err := h.load(dep); err != nil {
			return err
		}
		pkg.Imports[dep.PkgPath] = dep
	}
	return nil
}

func (h *hybridLoader) readExport(pkg *packages.Package) error {
	file, err := os.Open(pkg.ExportFile)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	r, err := gcexportdata.NewReader(file) //nolint:staticcheck // SA1019: Read alone requires Go 1.28 export files.
	if err != nil {
		return fmt.Errorf("read export data for %s: %w", pkg.PkgPath, err)
	}
	tpkg, err := gcexportdata.Read(r, h.fset, h.imported, pkg.PkgPath)
	if err != nil {
		return fmt.Errorf("read export data for %s: %w", pkg.PkgPath, err)
	}
	pkg.Types = tpkg
	return nil
}

// check parses and type-checks pkg from source (overlay bytes first), recording
// diagnostics on pkg.Errors only in strict mode.
func (h *hybridLoader) check(pkg *packages.Package) {
	pkg.Syntax = nil
	for _, path := range pkg.CompiledGoFiles {
		var src any
		if data, ok := h.overlay[path]; ok {
			src = data
		}
		file, err := parser.ParseFile(h.fset, path, src, parser.ParseComments)
		if err != nil && !h.allowErrors {
			pkg.Errors = append(pkg.Errors, parseErrors(path, err)...)
		}
		if file != nil {
			pkg.Syntax = append(pkg.Syntax, file)
		}
	}
	config := &types.Config{
		Importer: importerFunc(func(path string) (*types.Package, error) {
			if dep := pkg.Imports[path]; dep != nil && dep.Types != nil {
				return dep.Types, nil
			}
			if tpkg := h.imported[path]; tpkg != nil {
				return tpkg, nil
			}
			return nil, fmt.Errorf("no loaded package for import %s", path)
		}),
		Sizes:            pkg.TypesSizes,
		IgnoreFuncBodies: h.allowErrors,
		Error:            func(error) {},
	}
	if !h.allowErrors {
		config.Error = func(err error) {
			var typeErr types.Error
			if errors.As(err, &typeErr) {
				pkg.Errors = append(pkg.Errors, packages.Error{Pos: typeErr.Fset.Position(typeErr.Pos).String(), Msg: typeErr.Msg, Kind: packages.TypeError})
				return
			}
			pkg.Errors = append(pkg.Errors, packages.Error{Msg: err.Error(), Kind: packages.TypeError})
		}
	}
	if pkg.Module != nil && pkg.Module.GoVersion != "" {
		config.GoVersion = "go" + strings.TrimPrefix(pkg.Module.GoVersion, "go")
	}
	// Diagnostics reach pkg.Errors through config.Error; the summary error is redundant.
	pkg.Types, _ = config.Check(pkg.PkgPath, h.fset, pkg.Syntax, nil)
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

func parseErrors(path string, err error) []packages.Error {
	var list scanner.ErrorList
	if !errors.As(err, &list) {
		return []packages.Error{{Pos: path, Msg: err.Error(), Kind: packages.ParseError}}
	}
	out := make([]packages.Error, 0, len(list))
	for _, e := range list {
		out = append(out, packages.Error{Pos: e.Pos.String(), Msg: e.Msg, Kind: packages.ParseError})
	}
	return out
}

// hasTrimmedExportPositions reports whether value's export data carries
// non-absolute (trimmed) declaration positions.
func hasTrimmedExportPositions(pkg *packages.Package) bool {
	if pkg.Types == nil || pkg.Fset == nil {
		return false
	}
	for _, name := range []string{"Value", "Map"} {
		obj, ok := pkg.Types.Scope().Lookup(name).(*types.TypeName)
		if !ok {
			continue
		}
		named, ok := obj.Type().(*types.Named)
		if !ok {
			continue
		}
		if pos := pkg.Fset.Position(obj.Pos()).Filename; pos != "" && !filepath.IsAbs(pos) {
			return true
		}
		for i := 0; i < named.NumMethods(); i++ {
			if pos := pkg.Fset.Position(named.Method(i).Pos()).Filename; pos != "" && !filepath.IsAbs(pos) {
				return true
			}
		}
	}
	return false
}
