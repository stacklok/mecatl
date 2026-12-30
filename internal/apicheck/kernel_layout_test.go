package apicheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// kernelLayoutRoots are the seven trees governed by engine/kernel/AGENTS.md's
// outside-in declaration order and section-banner convention.
var kernelLayoutRoots = []string{
	"engine/kernel",
	"engine/adapter/history",
	"engine/adapter/kernel",
	"internal/dtogen",
	"provider/anthropic/kernel",
	"provider/openai/kernel",
	"adapters/history",
}

// TestKernelOutsideInLayout enforces the lightweight outside-in declaration
// order, section-banner, and package-level file-private boundary rules across
// the seven kernel-governed trees (see engine/kernel/AGENTS.md).
func TestKernelOutsideInLayout(t *testing.T) {
	t.Parallel()
	repo := repoRoot(t)

	pkgDirs := make(map[string][]string)
	for _, relRoot := range kernelLayoutRoots {
		absRoot := filepath.Join(repo, relRoot)
		err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			base := filepath.Base(path)
			if !strings.HasSuffix(base, ".go") || strings.HasSuffix(base, "_test.go") {
				return nil
			}
			dir := filepath.Dir(path)
			pkgDirs[dir] = append(pkgDirs[dir], path)
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", relRoot, err)
		}
	}

	checkedFiles := 0
	var allViolations []string
	for _, dir := range slices.Sorted(maps.Keys(pkgDirs)) {
		files := pkgDirs[dir]
		slices.Sort(files)
		fset := token.NewFileSet()
		parsed := make([]layoutParsedFile, 0, len(files))
		for _, absPath := range files {
			af, err := parser.ParseFile(fset, absPath, nil, parser.ParseComments)
			if err != nil {
				t.Fatalf("parse %s: %v", absPath, err)
			}
			rel, err := filepath.Rel(repo, absPath)
			if err != nil {
				t.Fatalf("rel %s: %v", absPath, err)
			}
			rel = filepath.ToSlash(rel)
			checkable := isKernelLayoutCheckedFile(absPath)
			if checkable {
				checkedFiles++
			}
			parsed = append(parsed, layoutParsedFile{
				relPath:   rel,
				astFile:   af,
				checkable: checkable,
			})
		}
		allViolations = append(allViolations, checkKernelPackageLayout(fset, parsed)...)
	}

	if checkedFiles == 0 {
		t.Fatal("expected to check kernel implementation files, found 0")
	}
	if len(allViolations) > 0 {
		t.Fatalf("kernel layout violations (%d):\n%s", len(allViolations), strings.Join(allViolations, "\n"))
	}
}

// TestKernelLayoutChecker pins positive and negative controls for
// checkKernelPackageLayout so rule regressions fail loudly.
func TestKernelLayoutChecker(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		files       map[string]string
		wantMatches []string // empty => expect zero violations; otherwise every substring must match
	}{
		{
			name: "neg_exported_after_unexported",
			files: map[string]string{
				"a.go": `package p

func helper() {}

type Exported struct{}
`,
			},
			wantMatches: []string{"exported declaration"},
		},
		{
			name: "neg_unexported_missing_banner_after_exported",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

func helper() {}
`,
			},
			wantMatches: []string{"missing section banner"},
		},
		{
			name: "neg_file_private_before_package_internal_banner",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

// --- File-private helpers ---

func priv() {}

// --- Package-internal caller surface ---

func shared() {}
`,
				"b.go": `package p

func Use() { shared() }
`,
			},
			wantMatches: []string{"Package-internal banner appears after File-private"},
		},
		{
			name: "neg_all_unexported_two_tier_missing_banners",
			files: map[string]string{
				"a.go": `package p

func shared() {}

func priv() {}
`,
				"b.go": `package p

func Use() { shared() }
`,
			},
			wantMatches: []string{"requires both Package-internal and File-private banners"},
		},
		{
			name: "neg_non_standard_banner",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

// --- Internal helpers ---

func helper() {}
`,
			},
			wantMatches: []string{"non-standard section banner"},
		},
		{
			name: "neg_banner_missing_blank_line",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

// --- File-private helpers ---
func helper() {}
`,
			},
			wantMatches: []string{"without separating blank line"},
		},
		{
			name: "neg_package_internal_banner_after_first_non_exported_decl",
			files: map[string]string{
				"a.go": `package p

func shared() {}

// --- Package-internal caller surface ---

func shared2() {}

// --- File-private helpers ---

func priv() {}
`,
				"b.go": `package p

func Use() { shared(); shared2() }
`,
			},
			wantMatches: []string{"Package-internal banner must precede first non-exported declaration"},
		},
		{
			name: "neg_sibling_calls_file_private_func",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

// --- File-private helpers ---

func secret() {}
`,
				"b.go": `package p

func Use() { secret() }
`,
			},
			wantMatches: []string{"sibling b.go references file-private declaration secret"},
		},
		{
			name: "neg_sibling_uses_file_private_type_const_var",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

// --- File-private state and helpers ---

type privType struct{}
const privConst = 1
var privVar = 2
`,
				"b.go": `package p

func Use() any {
	_ = privConst
	_ = privVar
	return privType{}
}
`,
			},
			wantMatches: []string{
				"sibling b.go references file-private declaration privType",
				"sibling b.go references file-private declaration privConst",
				"sibling b.go references file-private declaration privVar",
			},
		},
		{
			name: "neg_sibling_shadow_ends_with_scope",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

// --- File-private helpers ---

func secret() {}
`,
				"b.go": `package p

func A(secret int) { _ = secret }

func B() { secret() }
`,
			},
			wantMatches: []string{"sibling b.go references file-private declaration secret"},
		},
		{
			name: "neg_generated_sibling_calls_file_private_func",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

// --- File-private helpers ---

func validateHelper() {}
`,
				"zz_cbor_generated.go": `package p

func generated() { validateHelper() }
`,
			},
			wantMatches: []string{"sibling zz_cbor_generated.go references file-private declaration validateHelper"},
		},
		{
			name: "neg_boundary_banner_file_private_when_sibling_references",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

// --- File-private helpers ---

func shared() {}
`,
				"b.go": `package p

func Use() { shared() }
`,
			},
			wantMatches: []string{"must be Package-internal"},
		},
		{
			name: "neg_banner_inside_exported_section",
			files: map[string]string{
				"a.go": `package p

type A struct{}

// --- File-private helpers ---

type B struct{}
`,
			},
			wantMatches: []string{"banner appears inside exported section"},
		},
		{
			name: "pos_var_blank_interface_assertion_beside_exported_type",
			files: map[string]string{
				"a.go": `package p

type Iface interface{ M() }

type Exported struct{}

var _ Iface = (*Exported)(nil)

func (*Exported) M() {}

// --- File-private helpers ---

func helper() {}
`,
			},
		},
		{
			name: "pos_exported_method_on_unexported_receiver_in_private_and_internal",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

// --- Package-internal caller surface ---

type sharedGate struct{}

func (*sharedGate) Commit() {}

// --- File-private retryingGate decorator and helpers ---

type retryingGate struct{}

var _ interface{ Commit() } = (*retryingGate)(nil)

func (*retryingGate) Commit() {}
`,
				"b.go": `package p

func Use(g *sharedGate) { g.Commit() }
`,
			},
		},
		{
			name: "pos_commit_op_style_method_tail_no_file_private_banner",
			files: map[string]string{
				"a.go": `package p

type Runtime struct{}

func (*Runtime) Public() {}

// --- Package-internal caller surface ---

type commitOp struct{}

func (*Runtime) startCommit() *commitOp { return &commitOp{} }

func (*Runtime) finishCommit(*commitOp) {}
`,
				"b.go": `package p

func Use(r *Runtime) {
	op := r.startCommit()
	r.finishCommit(op)
}
`,
			},
		},
		{
			name: "pos_signature_exposed_type_in_all_unexported_file_no_file_private_banner",
			files: map[string]string{
				"a.go": `package p

type opT struct{}

func shared() *opT { return &opT{} }
`,
				"b.go": `package p

func Use() { _ = shared() }
`,
			},
		},
		{
			name: "pos_pure_single_tier_files_without_banners",
			files: map[string]string{
				"exported_only.go": `package p

type OnlyExported struct{}

func New() *OnlyExported { return &OnlyExported{} }
`,
				"private_only.go": `package p

func mainHelper() {}
`,
				"internal_only.go": `package p

func pkgOnly() {}
`,
				"caller.go": `package p

func Call() { pkgOnly() }
`,
			},
		},
		{
			name: "pos_all_unexported_two_tier_with_both_banners",
			files: map[string]string{
				"a.go": `package p

// --- Package-internal caller surface ---

func shared() {}

// --- File-private helpers ---

func priv() {}
`,
				"b.go": `package p

func Use() { shared() }
`,
			},
		},
		{
			name: "pos_sibling_local_var_shadows_file_private_helper",
			files: map[string]string{
				"a.go": `package p

type Exported struct{}

// --- File-private state and helpers ---

type state struct{ n int }

func helper() {}
`,
				"b.go": `package p

func Use(helper int) int {
	state := helper + 1
	h := holder{state: state}
	return h.state
}

// --- File-private state and helpers ---

type holder struct{ state int }
`,
			},
		},
		{
			name: "pos_grouped_const_with_blank_and_iota",
			files: map[string]string{
				"a.go": `package p

type Kind int

const (
	_ Kind = iota
	KindOne
	KindTwo
)

// --- File-private state and helpers ---

const (
	_ = iota
	privOne
)
`,
			},
		},
		{
			name: "pos_generic_exported_method_and_type_alias",
			files: map[string]string{
				"a.go": `package p

type Box[T any] struct{ V T }

type Alias = Box[int]

func (b Box[T]) Get() T { return b.V }

// --- File-private helpers ---

type privBox[T any] struct{ v T }

func (b privBox[T]) Get() T { return b.v }
`,
			},
		},
		{
			name: "pos_comment_separator_inside_function_body_not_a_banner",
			files: map[string]string{
				"a.go": `package p

func Exported() {
	// --- phase 1 ---
	_ = 1
}
`,
			},
		},
		{
			name: "pos_doc_and_generated_files_exempt_from_layout",
			files: map[string]string{
				"doc.go": `package p

func helper() {}

type Exported struct{}
`,
				"zz_views_generated.go": `package p

func genHelper() {}

type GenExported struct{}
`,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fset := token.NewFileSet()
			names := slices.Sorted(maps.Keys(tc.files))

			parsed := make([]layoutParsedFile, 0, len(names))
			for _, name := range names {
				af, err := parser.ParseFile(fset, name, tc.files[name], parser.ParseComments)
				if err != nil {
					t.Fatalf("parse %s: %v", name, err)
				}
				parsed = append(parsed, layoutParsedFile{
					relPath:   name,
					astFile:   af,
					checkable: isKernelLayoutCheckedFile(name),
				})
			}

			violations := checkKernelPackageLayout(fset, parsed)
			if len(tc.wantMatches) == 0 {
				if len(violations) > 0 {
					t.Fatalf("expected 0 violations, got:\n%s", strings.Join(violations, "\n"))
				}
				return
			}
			for _, want := range tc.wantMatches {
				if !slices.ContainsFunc(violations, func(v string) bool { return strings.Contains(v, want) }) {
					t.Fatalf("expected violation matching %q, got:\n%s", want, strings.Join(violations, "\n"))
				}
			}
		})
	}
}

type layoutParsedFile struct {
	relPath   string
	astFile   *ast.File
	checkable bool
}

type layoutBannerKind int

const (
	layoutBannerNone layoutBannerKind = iota
	layoutBannerPackageInternal
	layoutBannerFilePrivate
	layoutBannerNonStandard
)

type layoutBanner struct {
	kind  layoutBannerKind
	group *ast.CommentGroup
	line  int
	text  string
}

type layoutDecl struct {
	decl           ast.Decl
	name           string
	isExportedTier bool
	isBlankVar     bool
	isMethod       bool
	pkgNames       []string // unexported non-method package-level identifiers declared here
	docPos         token.Pos
	pos            token.Pos
	end            token.Pos
	line           int
}

func isKernelLayoutCheckedFile(path string) bool {
	base := filepath.Base(path)
	if !strings.HasSuffix(base, ".go") || strings.HasSuffix(base, "_test.go") {
		return false
	}
	if base == "doc.go" {
		return false
	}
	if strings.HasPrefix(base, "zz_") && strings.HasSuffix(base, "_generated.go") {
		return false
	}
	return true
}

func checkKernelPackageLayout(fset *token.FileSet, files []layoutParsedFile) []string {
	// Precompute lexical free-identifier and selector references for every file
	// in the package (including generated zz_*_generated.go siblings).
	fileRefs := make([]map[string]bool, len(files))
	fileSels := make([]map[string]bool, len(files))
	for i, f := range files {
		fileRefs[i], fileSels[i] = collectLexicalRefs(f.astFile)
	}

	var violations []string
	for i, f := range files {
		if !f.checkable {
			continue
		}
		siblingRefs := make(map[string]bool)
		siblingSels := make(map[string]bool)
		siblingRefBy := make(map[string][]string)
		for j, other := range files {
			if j == i {
				continue
			}
			for id := range fileRefs[j] {
				siblingRefs[id] = true
				siblingRefBy[id] = append(siblingRefBy[id], other.relPath)
			}
			for sel := range fileSels[j] {
				siblingSels[sel] = true
			}
		}
		violations = append(violations, checkKernelFileLayout(fset, f, siblingRefs, siblingSels, siblingRefBy)...)
	}
	return violations
}

func checkKernelFileLayout(
	fset *token.FileSet,
	f layoutParsedFile,
	siblingRefs map[string]bool,
	siblingSels map[string]bool,
	siblingRefBy map[string][]string,
) []string {
	var decls []layoutDecl
	headerEnd := f.astFile.Name.End()
	for _, d := range f.astFile.Decls {
		if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.IMPORT {
			if gd.End() > headerEnd {
				headerEnd = gd.End()
			}
			continue
		}
		decls = append(decls, classifyLayoutDecl(fset, d))
	}
	if len(decls) == 0 {
		return nil
	}

	banners := collectLayoutBanners(fset, f.astFile, headerEnd, decls)
	var violations []string
	addViolation := func(format string, args ...any) {
		violations = append(violations, fmt.Sprintf("%s: %s", f.relPath, fmt.Sprintf(format, args...)))
	}

	// Check 1: tier order — every exported-tier decl precedes every non-exported-tier decl.
	lastExportedIdx := -1
	firstNonExportedIdx := -1
	seenNonExported := false
	for idx, d := range decls {
		if d.isBlankVar {
			continue
		}
		if d.isExportedTier {
			if seenNonExported {
				addViolation("line %d: exported declaration %s appears after non-exported declaration", d.line, d.name)
			}
			lastExportedIdx = idx
		} else if !seenNonExported {
			firstNonExportedIdx = idx
			seenNonExported = true
		}
	}

	// Banner syntax, spacing, exported-section placement, and relative order.
	var pkgBanners []layoutBanner
	var privBanners []layoutBanner
	for _, b := range banners {
		if b.kind == layoutBannerNonStandard {
			addViolation("line %d: non-standard section banner %q (use '// --- Package-internal ... ---' or '// --- File-private ... ---')", b.line, b.text)
			continue
		}
		bannerEndLine := fset.Position(b.group.End()).Line
		for _, d := range decls {
			if d.docPos >= b.group.Pos() && d.docPos <= b.group.End() {
				addViolation("line %d: banner attached to %s without separating blank line", b.line, d.name)
				break
			}
			if d.docPos > b.group.End() {
				if fset.Position(d.docPos).Line == bannerEndLine+1 {
					addViolation("line %d: banner must be separated from %s by a blank line", b.line, d.name)
				}
				break
			}
		}
		if lastExportedIdx != -1 && b.group.Pos() < decls[lastExportedIdx].end {
			addViolation("line %d: banner appears inside exported section (before %s at line %d)", b.line, decls[lastExportedIdx].name, decls[lastExportedIdx].line)
		}
		switch b.kind {
		case layoutBannerPackageInternal:
			pkgBanners = append(pkgBanners, b)
		case layoutBannerFilePrivate:
			privBanners = append(privBanners, b)
		}
	}

	for _, pb := range pkgBanners {
		for _, fb := range privBanners {
			if pb.group.Pos() > fb.group.Pos() {
				addViolation("line %d: Package-internal banner appears after File-private banner (line %d)", pb.line, fb.line)
			}
		}
	}

	// Compute sibling-referenced non-method package-level decls and signature-exposed
	// unexported types in this file (strict under-approximation for Check 2).
	localUnexportedTypes := make(map[string]bool)
	for _, d := range decls {
		gd, ok := d.decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts := spec.(*ast.TypeSpec)
			if !ts.Name.IsExported() {
				localUnexportedTypes[ts.Name.Name] = true
			}
		}
	}

	exposedPkgNames := make(map[string]bool)
	hasDirectSiblingRef := false
	for _, d := range decls {
		if d.isExportedTier || d.isBlankVar || d.isMethod {
			continue
		}
		for _, name := range d.pkgNames {
			if siblingRefs[name] {
				exposedPkgNames[name] = true
				hasDirectSiblingRef = true
			}
		}
	}

	// Fixed point: unexported types named in the signature/type of a sibling-referenced
	// decl (or a method whose name appears as a selector in a sibling file) stay in the
	// exposed set so Check 2 does not false-positive on signature-exposed helper types.
	for changed := true; changed; {
		changed = false
		markTypesIn := func(node ast.Node) {
			if node == nil {
				return
			}
			ast.Inspect(node, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if ok && localUnexportedTypes[id.Name] && !exposedPkgNames[id.Name] {
					exposedPkgNames[id.Name] = true
					changed = true
				}
				return true
			})
		}
		for _, d := range decls {
			if d.isExportedTier || d.isBlankVar {
				continue
			}
			switch x := d.decl.(type) {
			case *ast.FuncDecl:
				exposed := false
				if x.Recv == nil {
					exposed = exposedPkgNames[x.Name.Name]
				} else {
					exposed = siblingSels[x.Name.Name]
				}
				if exposed {
					markTypesIn(x.Type)
				}
			case *ast.GenDecl:
				if !slices.ContainsFunc(d.pkgNames, func(n string) bool { return exposedPkgNames[n] }) {
					continue
				}
				for _, spec := range x.Specs {
					switch sp := spec.(type) {
					case *ast.TypeSpec:
						markTypesIn(sp.Type)
					case *ast.ValueSpec:
						markTypesIn(sp.Type)
					}
				}
			}
		}
	}

	hasSibRefNonMethod := false
	hasUnrefNonMethod := false
	for _, d := range decls {
		if d.isExportedTier || d.isBlankVar || d.isMethod || len(d.pkgNames) == 0 {
			continue
		}
		if slices.ContainsFunc(d.pkgNames, func(n string) bool { return exposedPkgNames[n] }) {
			hasSibRefNonMethod = true
		} else {
			hasUnrefNonMethod = true
		}
	}

	// Check 2a: boundary banner between exported and non-exported sections.
	if lastExportedIdx != -1 && firstNonExportedIdx != -1 {
		lastExpEnd := decls[lastExportedIdx].end
		firstNonExpStart := decls[firstNonExportedIdx].docPos
		var boundaryBanner *layoutBanner
		for i := range banners {
			b := &banners[i]
			if b.kind != layoutBannerPackageInternal && b.kind != layoutBannerFilePrivate {
				continue
			}
			if b.group.Pos() > lastExpEnd && b.group.End() < firstNonExpStart {
				boundaryBanner = b
				break
			}
		}
		if boundaryBanner == nil {
			addViolation("line %d: missing section banner between exported and non-exported declarations", decls[firstNonExportedIdx].line)
		} else if hasDirectSiblingRef && boundaryBanner.kind != layoutBannerPackageInternal {
			addViolation("line %d: boundary banner must be Package-internal (file has sibling-referenced package-level declarations)", boundaryBanner.line)
		}
	}

	// Check 2b: strict under-approximation for two-tier unexported banners
	// (covers both 3-tier files and all-unexported 2-tier files).
	if hasSibRefNonMethod && hasUnrefNonMethod {
		if len(pkgBanners) == 0 || len(privBanners) == 0 {
			addViolation("file has both sibling-referenced and file-private non-method declarations; requires both Package-internal and File-private banners")
		} else if firstNonExportedIdx != -1 && pkgBanners[0].group.Pos() > decls[firstNonExportedIdx].docPos {
			addViolation("line %d: Package-internal banner must precede first non-exported declaration (line %d)", pkgBanners[0].line, decls[firstNonExportedIdx].line)
		}
	}

	// Check 3: no sibling non-test file may reference a non-method package-level
	// unexported declaration located below a File-private banner.
	if len(privBanners) > 0 {
		privStart := privBanners[0].group.Pos()
		for _, d := range decls {
			if d.isExportedTier || d.isBlankVar || d.isMethod || d.pos <= privStart {
				continue
			}
			for _, name := range d.pkgNames {
				if callers := siblingRefBy[name]; len(callers) > 0 {
					slices.Sort(callers)
					callers = slices.Compact(callers)
					addViolation("line %d: sibling %s references file-private declaration %s", d.line, strings.Join(callers, ", "), name)
				}
			}
		}
	}

	return violations
}

func classifyLayoutDecl(fset *token.FileSet, d ast.Decl) layoutDecl {
	base := layoutDecl{
		decl:   d,
		docPos: d.Pos(),
		pos:    d.Pos(),
		end:    d.End(),
		line:   fset.Position(d.Pos()).Line,
	}
	switch x := d.(type) {
	case *ast.FuncDecl:
		if x.Doc != nil {
			base.docPos = x.Doc.Pos()
		}
		if x.Recv == nil {
			base.name = x.Name.Name
			base.isExportedTier = x.Name.IsExported()
			if !base.isExportedTier {
				base.pkgNames = []string{x.Name.Name}
			}
			return base
		}
		recv := layoutReceiverTypeName(x.Recv)
		base.name = fmt.Sprintf("(%s).%s", recv, x.Name.Name)
		base.isExportedTier = x.Name.IsExported() && ast.IsExported(recv)
		base.isMethod = true
		return base
	case *ast.GenDecl:
		if x.Doc != nil {
			base.docPos = x.Doc.Pos()
		}
		if x.Tok == token.VAR && isLayoutBlankOnlyVar(x) {
			base.name = "var _"
			base.isBlankVar = true
			return base
		}
		var firstName string
		switch x.Tok {
		case token.TYPE:
			for _, spec := range x.Specs {
				ts := spec.(*ast.TypeSpec)
				if firstName == "" {
					firstName = ts.Name.Name
				}
				if ts.Name.IsExported() {
					base.isExportedTier = true
				} else {
					base.pkgNames = append(base.pkgNames, ts.Name.Name)
				}
			}
		case token.CONST, token.VAR:
			for _, spec := range x.Specs {
				vs := spec.(*ast.ValueSpec)
				for _, id := range vs.Names {
					if id.Name == "_" {
						continue
					}
					if firstName == "" {
						firstName = id.Name
					}
					if id.IsExported() {
						base.isExportedTier = true
					} else {
						base.pkgNames = append(base.pkgNames, id.Name)
					}
				}
			}
		}
		if firstName == "" {
			firstName = x.Tok.String()
		}
		base.name = firstName
		return base
	default:
		return base
	}
}

func layoutReceiverTypeName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	expr := recv.List[0].Type
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
		case *ast.IndexExpr:
			expr = e.X
		case *ast.IndexListExpr:
			expr = e.X
		case *ast.Ident:
			return e.Name
		default:
			return ""
		}
	}
}

func isLayoutBlankOnlyVar(d *ast.GenDecl) bool {
	if d.Tok != token.VAR || len(d.Specs) == 0 {
		return false
	}
	for _, spec := range d.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			return false
		}
		for _, id := range vs.Names {
			if id.Name != "_" {
				return false
			}
		}
	}
	return true
}

func collectLayoutBanners(fset *token.FileSet, af *ast.File, headerEnd token.Pos, decls []layoutDecl) []layoutBanner {
	var banners []layoutBanner
	for _, cg := range af.Comments {
		if cg.End() <= headerEnd || len(cg.List) == 0 {
			continue
		}
		// Ignore comment separators inside declaration bodies (for example `// --- step 1 ---`).
		if slices.ContainsFunc(decls, func(d layoutDecl) bool {
			return cg.Pos() >= d.pos && cg.End() <= d.end
		}) {
			continue
		}
		first := strings.TrimSpace(cg.List[0].Text)
		if !strings.HasPrefix(first, "// ---") {
			continue
		}
		kind := layoutBannerNonStandard
		if strings.HasPrefix(first, "// --- Package-internal ") && strings.HasSuffix(first, " ---") {
			kind = layoutBannerPackageInternal
		} else if strings.HasPrefix(first, "// --- File-private ") && strings.HasSuffix(first, " ---") {
			kind = layoutBannerFilePrivate
		}
		banners = append(banners, layoutBanner{
			kind:  kind,
			group: cg,
			line:  fset.Position(cg.Pos()).Line,
			text:  first,
		})
	}
	return banners
}

// collectLexicalRefs returns:
//   - freeRefs: identifiers unresolved within af (excluding imported package names),
//     using go/parser's file-local scope resolution so sibling package references are
//     distinguished from local variables, parameters, type parameters, and struct fields
//   - sels: selector names (SelectorExpr.Sel.Name) referenced in af.
func collectLexicalRefs(af *ast.File) (freeRefs, sels map[string]bool) {
	freeRefs = make(map[string]bool)
	sels = make(map[string]bool)

	imports := make(map[string]bool, len(af.Imports))
	for _, imp := range af.Imports {
		if imp.Name != nil {
			if imp.Name.Name != "_" && imp.Name.Name != "." {
				imports[imp.Name.Name] = true
			}
			continue
		}
		p := strings.Trim(imp.Path.Value, `"`)
		if idx := strings.LastIndex(p, "/"); idx >= 0 {
			p = p[idx+1:]
		}
		imports[p] = true
	}

	//nolint:staticcheck // ast.File.Unresolved provides stdlib parser file-local scope resolution without go/types.
	for _, id := range af.Unresolved {
		if id.Name != "_" && !imports[id.Name] {
			freeRefs[id.Name] = true
		}
	}

	ast.Inspect(af, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel != nil {
			sels[sel.Sel.Name] = true
		}
		return true
	})
	return freeRefs, sels
}
