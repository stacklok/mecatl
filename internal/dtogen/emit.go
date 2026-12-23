package dtogen

import (
	"fmt"
	"go/format"
	"go/scanner"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// --- Package-internal caller surface ---

// emitter writes typed, finite helpers. It never imports or executes owner code.
// Helpers deliberately operate on concrete Go values, not an intermediate tree.
type emitter struct {
	nodes   []*shape // only shapes used by the selected operation bodies
	s       *schema
	b       strings.Builder
	imports map[string]string
	// sliceLists maps generated slice-of-views alias names to their instantiation.
	sliceLists map[string]sliceList
}

func emit(s *schema) ([]byte, error) {
	e := &emitter{s: s, imports: map[string]string{
		codecImportPath:                  "dtogenCodec",
		"github.com/jcalabro/atmos/cbor": "dtogenCBOR",
	}}
	for _, n := range s.nodes {
		if n.wire || s.loaded.Emit.clone || s.loaded.Emit.equal {
			e.nodes = append(e.nodes, n)
		}
	}
	e.collectImports()
	if len(e.nodes) != 0 {
		e.line("// %s groups this output's stateless helpers; policy stays per call.", implementationType)
		e.line("// Clone/Equal traverse whole values, including excluded fields; codec helpers traverse persisted fields only.")
		e.line("// Read helpers admit declarations before allocation; public entry points discard partial results on failure.")
		e.line("type %s struct{}", implementationType)
	}
	for _, n := range e.nodes {
		if named, ok := n.typ.(*types.Named); ok && named.Obj().Pkg() == s.loaded.Package.Types {
			e.root(n)
		}
	}
	// Whole-value traversal includes excluded fields so Clone/Equal cannot lose state;
	// only wire-reachable shapes receive persistence helpers.
	for _, n := range e.nodes {
		if t := e.valueType(n); t != e.typeName(n) {
			e.line("// %s avoids helper-local shadowing of %s.", t, e.typeName(n))
			e.line("type %s = %s", t, e.typeName(n))
		}
		commentType := types.TypeString(n.typ, func(p *types.Package) string {
			if p == s.loaded.Package.Types {
				return ""
			}
			return p.Name()
		})
		e.line("// Helpers %d: %s.", n.id, commentType)
		if s.loaded.Emit.clone && !n.overrides.clone {
			e.clone(n)
		}
		if s.loaded.Emit.equal && !n.overrides.equal {
			e.equal(n)
		}
		if n.wire {
			e.check(n)
			e.appendValue(n)
			e.decode(n)
		}
	}
	if s.loaded.Emit.view {
		if err := e.emitViews(s.loaded.Owners[s.loaded.Package.PkgPath].Config); err != nil {
			return nil, err
		}
	}
	if err := e.checkReserved(); err != nil {
		return nil, err
	}
	return e.source()
}

func (e *emitter) source() ([]byte, error) {
	var out strings.Builder
	fmt.Fprintf(&out, "%s\n\npackage %s\n\nimport (\n", GeneratedMarker, e.s.loaded.Package.Name)
	paths := make([]string, 0, len(e.imports))
	for path := range e.imports {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		fmt.Fprintf(&out, "%s %q\n", e.imports[path], path)
	}
	out.WriteString(")\n\n")
	out.WriteString(e.b.String())
	data, err := format.Source([]byte(out.String()))
	if err != nil {
		return nil, fmt.Errorf("format generated code: %w", err)
	}
	return data, nil
}

// checkReserved includes package-level declarations and file-local import aliases.
func (e *emitter) checkReserved() error {
	var reserved []string
	if len(e.nodes) != 0 {
		reserved = append(reserved, implementationType)
	}
	for _, n := range e.nodes {
		if t := e.valueType(n); t != e.typeName(n) {
			reserved = append(reserved, t)
		}
	}
	for _, alias := range e.imports {
		reserved = append(reserved, alias)
	}
	slices.Sort(reserved)
	for _, name := range reserved {
		if e.s.loaded.Package.Types.Scope().Lookup(name) != nil {
			return fmt.Errorf("handwritten declaration collides with generated %s", name)
		}
	}
	return nil
}

func (e *emitter) line(f string, args ...any) { fmt.Fprintf(&e.b, f+"\n", args...) }
func (e *emitter) typeName(n *shape) string {
	return types.TypeString(n.typ, func(p *types.Package) string {
		if p == e.s.loaded.Package.Types {
			return ""
		}
		if alias := e.imports[p.Path()]; alias != "" {
			return alias
		}
		alias := fmt.Sprintf("dtogenType%d", len(e.imports))
		e.imports[p.Path()] = alias
		return alias
	})
}

// --- File-private state and helpers ---

const implementationType = "dtogen"

// collectImports preserves type-alias assignment order before deciding which
// wire helpers need optional imports.
func (e *emitter) collectImports() {
	for _, n := range e.nodes {
		e.typeName(n)
	}
	hasMap, hasFields := false, false
	for _, n := range e.nodes {
		hasMap = hasMap || (n.wire && n.kind == shapeMap)
		hasFields = hasFields || (n.wire && (n.kind == shapeSlice || (n.kind == shapeStruct && n.representation == "" && len(wireFields(n)) > 0)))
	}
	if !slices.ContainsFunc(e.nodes, func(n *shape) bool {
		return n.wire && n.kind != shapeOwner && n.kind != shapePointer && n.kind != shapeString && (n.kind != shapeStruct || n.representation == "")
	}) {
		delete(e.imports, "github.com/jcalabro/atmos/cbor")
	}
	if !e.s.loaded.Emit.cbor {
		delete(e.imports, codecImportPath)
	}
	if hasMap {
		e.imports["slices"] = "dtogenSlices"
	}
	if hasFields {
		e.imports["fmt"] = "dtogenFmt"
	}
}

// valueType normally uses the actual Go type. Only shapes mentioning helper-local
// identifiers need a package alias, including containers of shadowed named types.
func (e *emitter) valueType(n *shape) string {
	t := e.typeName(n)
	var scan scanner.Scanner
	fset := token.NewFileSet()
	scan.Init(fset.AddFile("", -1, len(t)), []byte(t), nil, 0)
	for {
		_, tok, text := scan.Scan()
		if tok == token.EOF {
			return t
		}
		if tok == token.IDENT {
			switch text {
			case "h", "v", "w", "out", "limits", "data", "zero", "b", "err", "p", "r", "d", "cap", "x", "i", "k", "y", "ok", "count", "previous", "key", "keys", "seen", "a":
				return fmt.Sprintf("%sValue%d", implementationType, n.id)
			}
		}
	}
}

const unconstrainedFieldMax = "int(^uint(0)>>1)"

func fieldCap(f field) string {
	maximum := unconstrainedFieldMax
	if f.cap != "" {
		return "int(min(uint64(" + maximum + "), uint64(" + f.cap + ")))"
	}
	return maximum
}
func wireFields(n *shape) []field {
	var fields []field
	for _, f := range n.fields {
		if !f.excluded {
			fields = append(fields, f)
		}
	}
	slices.SortFunc(fields, func(a, b field) int {
		if len(a.wireName) != len(b.wireName) {
			return len(a.wireName) - len(b.wireName)
		}
		return strings.Compare(a.wireName, b.wireName)
	})
	return fields
}

// root emits the owner methods. Read assigns only after structural and local
// semantic success; only codec.Decode owns the trailing-data check.
func (e *emitter) root(n *shape) {
	t, id := e.typeName(n), n.id
	if n.wire {
		e.line("// CheckCBOR checks one value using shared operation accounting; fieldMax caps only its immediate representation.")
		e.line("func (v %s) CheckCBOR(b *dtogenCodec.Budget,depth,fieldMax int) error {if b==nil{return dtogenCodec.ErrInvalidLimits};if fieldMax<=0{return dtogenCodec.ErrInvalidLimits};return (%s{}).check%d(v,b,depth,fieldMax)}", t, implementationType, id)
		e.line("// AppendCBOR appends a stable value already admitted by CheckCBOR; it does not validate or account again.")
		e.line("func (v %s) AppendCBOR(dst []byte) []byte {return (%s{}).append%d(dst,v)}", t, implementationType, id)
		e.line("// ReadCBOR reads one value transactionally. Discard the reader after an error; receiver storage remains unchanged.")
		e.line("func (v *%s) ReadCBOR(r *dtogenCodec.Reader,depth,fieldMax int) error {if v==nil{return dtogenCodec.ErrInvalidData};if r==nil||fieldMax<=0{return dtogenCodec.ErrInvalidLimits};x,err:=(%s{}).read%d(r,depth,fieldMax);if err!=nil{return err};*v=x;return nil}", t, implementationType, id)
	}
	if e.s.loaded.Emit.clone && !n.overrides.clone {
		e.line("// Clone detaches mutable state, including excluded fields, without validation; nil collections remain nil.")
		if containsPrimitive(n.typ, map[types.Type]bool{}) {
			e.line("// It propagates value.ErrDepthExceeded panics when traversing structured values beyond their fixed local depth of 128.")
		}
		e.line("func (v %s) Clone() %s {return (%s{}).clone%d(v)}", t, t, implementationType, id)
	}
	if e.s.loaded.Emit.equal && !n.overrides.equal {
		e.line("// Equal compares all state without validation; nil and empty collections are equal, absent and present pointers differ.")
		if containsPrimitive(n.typ, map[types.Type]bool{}) {
			e.line("// It propagates value.ErrDepthExceeded panics on traversed structured values beyond local depth 128; shallow mismatches may return first.")
		}
		e.line("func (v %s) Equal(other %s) bool {return (%s{}).equal%d(v,other)}", t, t, implementationType, id)
	}
}

// cloneCall and equalCall dispatch authoritative whole-type overrides at every
// edge, without emitting a default public method or traversal body for that type.
func cloneCall(n *shape, value string) string {
	if n.overrides.clone {
		return "(" + value + ").Clone()"
	}
	return fmt.Sprintf("h.clone%d(%s)", n.id, value)
}

func equalCall(n *shape, left, right string) string {
	if n.overrides.equal {
		return "(" + left + ").Equal(" + right + ")"
	}
	return fmt.Sprintf("h.equal%d(%s,%s)", n.id, left, right)
}

func (e *emitter) clone(n *shape) {
	t := e.valueType(n)
	e.line("func (h %s) clone%d(v %s) %s {", implementationType, n.id, t, t)
	switch n.kind {
	case shapeOwner:
		e.line("return v.Clone()")
	case shapePointer:
		e.line("if v==nil{return nil};x:=%s;return (%s)(&x)", cloneCall(n.elem, "*v"), t)
	case shapeSlice, shapeBytes:
		e.line("if v==nil{return nil};out:=make(%s,len(v));for i:=range v{out[i]=%s};return out", t, cloneCall(n.elem, "v[i]"))
	case shapeMap:
		e.line("if v==nil{return nil};out:=make(%s,len(v));for k,x:=range v{out[k]=%s};return out", t, cloneCall(n.elem, "x"))
	case shapeArray:
		e.line("out:=v;for i:=range v{out[i]=%s};return out", cloneCall(n.elem, "v[i]"))
	case shapeBytesArray:
		if n.elem.overrides.clone || n.elem.kind == shapeOwner {
			e.line("out:=v;for i:=range v{out[i]=%s};return out", cloneCall(n.elem, "v[i]"))
		} else {
			e.line("return v")
		}
	case shapeStruct:
		e.line("out:=v")
		for _, f := range n.fields {
			e.line("out.%s=%s", f.name, cloneCall(f.value, "v."+f.name))
		}
		e.line("return out")
	default:
		e.line("return v")
	}
	e.line("}")
}
func (e *emitter) equal(n *shape) {
	t := e.valueType(n)
	e.line("func (h %s) equal%d(v,w %s) bool {", implementationType, n.id, t)
	switch n.kind {
	case shapeOwner:
		e.line("return v.Equal(w)")
	case shapePointer:
		e.line("if v==nil||w==nil{return v==nil&&w==nil};return %s", equalCall(n.elem, "*v", "*w"))
	case shapeBytes, shapeBytesArray, shapeArray, shapeSlice:
		e.line("if len(v)!=len(w){return false};for i:=range v{if !%s{return false}};return true", equalCall(n.elem, "v[i]", "w[i]"))
	case shapeMap:
		e.line("if len(v)!=len(w){return false};for k,x:=range v{y,ok:=w[k];if !ok||!%s{return false}};return true", equalCall(n.elem, "x", "y"))
	case shapeStruct:
		for _, f := range n.fields {
			e.line("if !%s{return false}", equalCall(f.value, "v."+f.name, "w."+f.name))
		}
		e.line("return true")
	default:
		e.line("return v==w")
	}
	e.line("}")
}

func (e *emitter) check(n *shape) {
	e.line("func (h %s) check%d(v %s,b *dtogenCodec.Budget,d,cap int) (err error) {", implementationType, n.id, e.valueType(n))
	if n.validator != "" {
		e.line("defer func(){if err==nil && v.%s()!=nil {err=dtogenCodec.ErrInvalidData}}()", n.validator)
	}
	if n.representation != "" {
		f := wireFields(n)[0]
		if n.representation == "cid" {
			e.line("return b.CheckCIDLink(d)")
		} else {
			e.line("return h.check%d(v.%s,b,d,int(min(uint64(cap),uint64(%s))))", f.value.id, f.name, fieldCap(f))
		}
		e.line("}")
		return
	}
	switch n.kind {
	case shapeOwner:
		e.line("return v.CheckCBOR(b,d,cap)")
	case shapeBool, shapeInt, shapeUint:
		e.line("return b.CheckScalar(d)")
	case shapeString:
		e.line("return b.CheckString(string(v),d,cap)")
	case shapeBytes, shapeBytesArray:
		e.line("return b.CheckBytes(len(v),d,cap)")
	case shapePointer:
		e.line("if v==nil{return dtogenCodec.ErrInvalidData};return h.check%d(*v,b,d,cap)", n.elem.id)
	case shapeSlice:
		e.line("if err:=b.CheckArray(len(v),d,cap);err!=nil{return err}")
		e.line("for i,x:=range v{if err:=h.check%d(x,b,d+1,%s);err!=nil{return dtogenFmt.Errorf(\"index %%d: %%w\",i,err)}};return nil", n.elem.id, unconstrainedFieldMax)
	case shapeMap:
		e.line("if err:=b.CheckMap(len(v),d,cap);err!=nil{return err}")
		e.line("for k,x:=range v{if err:=h.check%d(k,b,d+1,%s);err!=nil{return err};if err:=h.check%d(x,b,d+1,%s);err!=nil{return err}};return nil", n.key.id, unconstrainedFieldMax, n.elem.id, unconstrainedFieldMax)
	case shapeStruct:
		fields := wireFields(n)
		e.count(fields, "v")
		e.line("if err:=b.CheckMap(count,d,cap);err!=nil{return err}")
		for _, f := range fields {
			if f.optional {
				e.line("if %s {", optionalPresent(f, "v"))
			}
			e.line("if err:=b.CheckString(%q,d+1,int(^uint(0)>>1));err!=nil{return dtogenFmt.Errorf(%q,err)}", f.wireName, f.name+": %w")
			e.line("if err:=h.check%d(v.%s,b,d+1,%s);err!=nil{return dtogenFmt.Errorf(%q,err)}", f.value.id, f.name, fieldCap(f), f.name+": %w")
			if f.optional {
				e.line("}")
			}
		}
		e.line("return nil")
	}
	e.line("}")
}
func (e *emitter) count(fields []field, v string) {
	required := 0
	for _, f := range fields {
		if !f.optional {
			required++
		}
	}
	e.line("count:=%d", required)
	for _, f := range fields {
		if f.optional {
			e.line("if %s{count++}", optionalPresent(f, v))
		}
	}
}

func optionalPresent(f field, v string) string {
	if f.value.kind == shapeBool {
		return v + "." + f.name
	}
	return v + "." + f.name + "!=nil"
}

func (e *emitter) appendValue(n *shape) {
	e.line("func (h %s) append%d(out []byte,v %s) []byte {", implementationType, n.id, e.valueType(n))
	if n.representation != "" {
		f := wireFields(n)[0]
		if n.representation == "cid" {
			e.line("return dtogenCodec.AppendCIDLink(out,v.%s)", f.name)
		} else {
			e.line("return h.append%d(out,v.%s)", f.value.id, f.name)
		}
		e.line("}")
		return
	}
	switch n.kind {
	case shapeOwner:
		e.line("return v.AppendCBOR(out)")
	case shapeBool:
		e.line("return dtogenCBOR.AppendBool(out,bool(v))")
	case shapeInt:
		e.line("return dtogenCBOR.AppendInt(out,int64(v))")
	case shapeUint:
		e.line("return dtogenCBOR.AppendUint(out,uint64(v))")
	case shapeString:
		e.line("return dtogenCodec.AppendString(out,string(v))")
	case shapeBytes, shapeBytesArray:
		// []NamedByte cannot convert to []byte. Emit its header and elements directly.
		e.line("out=dtogenCBOR.AppendBytesHeader(out,uint64(len(v)));for _,x:=range v{out=append(out,byte(x))};return out")
	case shapePointer:
		e.line("return h.append%d(out,*v)", n.elem.id)
	case shapeSlice:
		e.line("out=dtogenCBOR.AppendArrayHeader(out,uint64(len(v)));for _,x:=range v{out=h.append%d(out,x)};return out", n.elem.id)
	case shapeMap:
		e.line("keys:=make([]%s,0,len(v));for k:=range v{keys=append(keys,k)}", e.valueType(n.key))
		e.line("dtogenSlices.SortFunc(keys,func(a,b %s)int{if len(a)!=len(b){return len(a)-len(b)};if a<b{return -1};if a>b{return 1};return 0})", e.valueType(n.key))
		e.line("out=dtogenCBOR.AppendMapHeader(out,uint64(len(v)));for _,k:=range keys{out=dtogenCBOR.AppendText(out,string(k));out=h.append%d(out,v[k])};return out", n.elem.id)
	case shapeStruct:
		fields := wireFields(n)
		e.count(fields, "v")
		e.line("out=dtogenCBOR.AppendMapHeader(out,uint64(count))")
		for _, f := range fields {
			if f.optional {
				e.line("if %s{", optionalPresent(f, "v"))
			}
			e.line("out=dtogenCBOR.AppendText(out,%q);out=h.append%d(out,v.%s)", f.wireName, f.value.id, f.name)
			if f.optional {
				e.line("}")
			}
		}
		e.line("return out")
	}
	e.line("}")
}

func (e *emitter) decode(n *shape) {
	t := e.valueType(n)
	e.line("func (h %s) read%d(r *dtogenCodec.Reader,d,cap int) (v %s,err error) {", implementationType, n.id, t)
	if n.validator != "" {
		e.line("defer func(){if err==nil && v.%s()!=nil {err=dtogenCodec.ErrInvalidData}}()", n.validator)
	}
	if n.representation != "" {
		e.readRepresentation(n)
		e.line("}")
		return
	}
	switch n.kind {
	case shapeOwner:
		e.line("err=v.ReadCBOR(r,d,cap);return v,err")
	case shapeBool, shapeString, shapeInt, shapeUint:
		method := map[shapeKind]string{shapeBool: "Bool", shapeString: "String", shapeInt: "Int", shapeUint: "Uint"}[n.kind]
		args := "d"
		if n.kind == shapeString {
			args += ",cap"
		}
		e.line("x,err:=r.%s(%s);if err!=nil{return v,err}", method, args)
		if n.kind == shapeInt && n.bits < 64 {
			e.line("if x < -(1<<%d)||x>(1<<%d)-1{return v,dtogenCodec.ErrInvalidData}", n.bits-1, n.bits-1)
		}
		if n.kind == shapeUint && n.bits < 64 {
			e.line("if x>(1<<%d)-1{return v,dtogenCodec.ErrInvalidData}", n.bits)
		}
		e.line("return %s(x),nil", t)
	case shapeBytes, shapeBytesArray:
		if n.kind == shapeBytesArray {
			e.line("x,err:=r.FixedBytes(d,cap,%d);if err!=nil{return v,err}", n.length)
		} else {
			e.line("x,err:=r.Bytes(d,cap);if err!=nil{return v,err}")
			e.line("v=make(%s,len(x))", t)
		}
		e.line("for i:=range x{v[i]=%s(x[i])};return v,nil", e.valueType(n.elem))
	case shapePointer:
		e.line("x,err:=h.read%d(r,d,cap);if err!=nil{return v,err};return (%s)(&x),nil", n.elem.id, t)
	case shapeSlice:
		e.line("count,err:=r.Array(d,cap);if err!=nil{return v,err};v=make(%s,count)", t)
		e.line("for i:=range v{v[i],err=h.read%d(r,d+1,%s);if err!=nil{return v,dtogenFmt.Errorf(\"index %%d: %%w\",i,err)}};return v,nil", n.elem.id, unconstrainedFieldMax)
	case shapeMap:
		e.line("count,err:=r.Map(d,cap);if err!=nil{return v,err};v=make(%s,count);previous:=\"\"", t)
		e.line("for i:=0;i<count;i++{k,err:=h.read%d(r,d+1,%s);if err!=nil{return v,err};key:=string(k)", n.key.id, unconstrainedFieldMax)
		e.order()
		e.line("x,err:=h.read%d(r,d+1,%s);if err!=nil{return v,err};v[k]=x};return v,nil", n.elem.id, unconstrainedFieldMax)
	case shapeStruct:
		fields := wireFields(n)
		e.line("count,err:=r.Map(d,cap);if err!=nil{return v,err};previous:=\"\"")
		if len(fields) > 0 {
			e.line("var seen [%d]bool", len(fields))
		}
		e.line("for i:=0;i<count;i++{key,err:=r.String(d+1,int(^uint(0)>>1));if err!=nil{return v,err}")
		e.order()
		e.line("switch key {")
		for i, f := range fields {
			e.line("case %q:seen[%d]=true;v.%s,err=h.read%d(r,d+1,%s);if err!=nil{return v,dtogenFmt.Errorf(%q,err)}", f.wireName, i, f.name, f.value.id, fieldCap(f), f.name+": %w")
		}
		e.line("default:return v,dtogenCodec.ErrInvalidData\n}}")
		for i, f := range fields {
			if !f.optional {
				e.line("if !seen[%d]{return v,dtogenCodec.ErrInvalidData}", i)
			}
		}
		e.line("return v,nil")
	}
	e.line("}")
}
func (e *emitter) readRepresentation(n *shape) {
	f := wireFields(n)[0]
	if n.representation == "cid" {
		e.line("v.%s,err=r.CIDLink(d);return v,err", f.name)
	} else {
		e.line("v.%s,err=h.read%d(r,d,int(min(uint64(cap),uint64(%s))));return v,err", f.name, f.value.id, fieldCap(f))
	}
}

func (e *emitter) order() {
	e.line("// Strict canonical key ordering also rejects duplicates before assignment can overwrite them.")
	e.line("if i>0&&(len(key)<len(previous)||(len(key)==len(previous)&&key<=previous)){return v,dtogenCodec.ErrInvalidData};previous=key")
}
