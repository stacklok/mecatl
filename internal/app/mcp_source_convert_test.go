package app

import (
	"reflect"
	"strconv"
	"testing"

	mcpsource "github.com/stacklok/mecatl/internal/adapter/mcp/source"
	serveradapter "github.com/stacklok/mecatl/internal/adapter/server"
)

// sameStructShape reports every difference in field names and types between a
// and b. Slices compare their element types and structs compare field by field,
// so []ServerInfo against []MCPServerInfo is checked element-wise rather than
// rejected for being different named types.
func sameStructShape(path string, a, b reflect.Type) []string {
	if a.Kind() != b.Kind() {
		return []string{path + ": kind " + a.Kind().String() + " vs " + b.Kind().String()}
	}
	switch a.Kind() {
	case reflect.Slice:
		return sameStructShape(path+"[]", a.Elem(), b.Elem())
	case reflect.Struct:
		var diffs []string
		if a.NumField() != b.NumField() {
			diffs = append(diffs, path+": field count "+a.Name()+"="+strconv.Itoa(a.NumField())+" vs "+b.Name()+"="+strconv.Itoa(b.NumField()))
		}
		for i := 0; i < a.NumField() && i < b.NumField(); i++ {
			fa, fb := a.Field(i), b.Field(i)
			if fa.Name != fb.Name {
				diffs = append(diffs, path+": field "+strconv.Itoa(i)+" named "+fa.Name+" vs "+fb.Name)
				continue
			}
			diffs = append(diffs, sameStructShape(path+"."+fa.Name, fa.Type, fb.Type)...)
		}
		return diffs
	default:
		if a != b {
			return []string{path + ": type " + a.String() + " vs " + b.String()}
		}
		return nil
	}
}

// TestMCPSourceCopiesStayInStep fails when a field is added to, removed from,
// renamed or retyped on one side of the copied MCP inventory structs. The server
// owns MCPSourceInfo and MCPServerInfo so that it does not import the resolver;
// this test is what keeps the copies equal to the resolver's types.
func TestMCPSourceCopiesStayInStep(t *testing.T) {
	for _, pair := range []struct {
		name         string
		source, copy reflect.Type
	}{
		{"SourceInfo", reflect.TypeOf(mcpsource.SourceInfo{}), reflect.TypeOf(serveradapter.MCPSourceInfo{})},
		{"ServerInfo", reflect.TypeOf(mcpsource.ServerInfo{}), reflect.TypeOf(serveradapter.MCPServerInfo{})},
	} {
		if diffs := sameStructShape(pair.name, pair.source, pair.copy); len(diffs) > 0 {
			t.Errorf("%s copy drifted from source.%s: %v", pair.name, pair.name, diffs)
		}
	}
}

// requireNoZeroFields fails when any field of v, recursively through slices, is
// its zero value. It makes the round-trip fixture prove that every field is set,
// so a field added to both structs but forgotten in the conversion is caught.
func requireNoZeroFields(t *testing.T, path string, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			requireNoZeroFields(t, path+"."+v.Type().Field(i).Name, v.Field(i))
		}
	case reflect.Slice:
		if v.Len() == 0 {
			t.Errorf("%s is empty in the fixture", path)
		}
		for i := 0; i < v.Len(); i++ {
			requireNoZeroFields(t, path+"[]", v.Index(i))
		}
	default:
		if v.IsZero() {
			t.Errorf("%s is zero in the fixture", path)
		}
	}
}

func fullMCPSourceInfos() []mcpsource.SourceInfo {
	return []mcpsource.SourceInfo{{
		Name:    "toolhive(default)",
		Kind:    "toolhive",
		Enabled: true,
		Group:   "default",
		Servers: []mcpsource.ServerInfo{
			{Name: "alpha", URL: "http://a", Transport: "streamable-http", Group: "default"},
			{Name: "beta", URL: "http://b", Transport: "streamable-http", Group: "other"},
		},
		Diagnostics: []string{"skipped foo", "skipped bar"},
	}}
}

// fullServerMCPSources is fullMCPSourceInfos written by hand in the server's
// types, so the conversion is compared with a value that does not come from it.
func fullServerMCPSources() []serveradapter.MCPSourceInfo {
	return []serveradapter.MCPSourceInfo{{
		Name:    "toolhive(default)",
		Kind:    "toolhive",
		Enabled: true,
		Group:   "default",
		Servers: []serveradapter.MCPServerInfo{
			{Name: "alpha", URL: "http://a", Transport: "streamable-http", Group: "default"},
			{Name: "beta", URL: "http://b", Transport: "streamable-http", Group: "other"},
		},
		Diagnostics: []string{"skipped foo", "skipped bar"},
	}}
}

// TestMCPSourceConversionMapsEachField compares the conversion with a value
// written by hand, so two fields swapped by the conversion cannot pass.
func TestMCPSourceConversionMapsEachField(t *testing.T) {
	original := fullMCPSourceInfos()
	requireNoZeroFields(t, "SourceInfo", reflect.ValueOf(original[0]))
	if got, want := serverMCPSources(original), fullServerMCPSources(); !reflect.DeepEqual(got, want) {
		t.Fatalf("serverMCPSources = %+v, want %+v", got, want)
	}
}

func TestMCPSourceConversionDoesNotAlias(t *testing.T) {
	original := fullMCPSourceInfos()
	converted := serverMCPSources(original)
	converted[0].Servers[0].Name = "mutated"
	converted[0].Diagnostics[0] = "mutated"
	converted[0].Name = "mutated"
	if !reflect.DeepEqual(original, fullMCPSourceInfos()) {
		t.Fatalf("mutating the converted value changed the source: %+v", original)
	}
}

func TestCloneServerMCPSources(t *testing.T) {
	original := fullServerMCPSources()
	cloned := cloneServerMCPSources(original)
	if !reflect.DeepEqual(cloned, fullServerMCPSources()) {
		t.Fatalf("clone = %+v, want %+v", cloned, fullServerMCPSources())
	}
	cloned[0].Servers[1].URL = "mutated"
	cloned[0].Diagnostics[1] = "mutated"
	cloned[0].Name = "mutated"
	if !reflect.DeepEqual(original, fullServerMCPSources()) {
		t.Fatalf("mutating the clone changed the original: %+v", original)
	}
}

func TestMCPSourceConversionKeepsEmptyListsNil(t *testing.T) {
	// The clone helpers this pair replaces left an empty Servers or Diagnostics
	// list nil; the conversion and the clone keep that, so the values a service
	// hands out are unchanged by the type copy.
	for name, fn := range map[string]func(servers bool, diagnostics bool) []serveradapter.MCPSourceInfo{
		"convert": func(servers, diagnostics bool) []serveradapter.MCPSourceInfo {
			in := mcpsource.SourceInfo{Name: "static"}
			if servers {
				in.Servers = []mcpsource.ServerInfo{}
			}
			if diagnostics {
				in.Diagnostics = []string{}
			}
			return serverMCPSources([]mcpsource.SourceInfo{in})
		},
		"clone": func(servers, diagnostics bool) []serveradapter.MCPSourceInfo {
			in := serveradapter.MCPSourceInfo{Name: "static"}
			if servers {
				in.Servers = []serveradapter.MCPServerInfo{}
			}
			if diagnostics {
				in.Diagnostics = []string{}
			}
			return cloneServerMCPSources([]serveradapter.MCPSourceInfo{in})
		},
	} {
		// Nil lists, empty lists, and each one alone.
		for _, c := range []struct{ servers, diagnostics bool }{{false, false}, {true, true}, {true, false}, {false, true}} {
			got := fn(c.servers, c.diagnostics)
			if len(got) != 1 || got[0].Servers != nil || got[0].Diagnostics != nil {
				t.Errorf("%s with empty lists %+v = %#v, want nil Servers and Diagnostics", name, c, got)
			}
		}
	}
	if got := serverMCPSources(nil); got == nil || len(got) != 0 {
		t.Fatalf("nil input = %#v, want an empty non-nil slice", got)
	}
	if got := cloneServerMCPSources(nil); got == nil || len(got) != 0 {
		t.Fatalf("clone of nil = %#v, want an empty non-nil slice", got)
	}
}

// TestMCPReconcilerStatusSnapshotIsADeepCopy pins that statusSnapshot hands out
// a copy: mutating one snapshot changes neither the cached status nor the next
// snapshot.
func TestMCPReconcilerStatusSnapshotIsADeepCopy(t *testing.T) {
	r := &mcpSourceReconciler{status: serveradapter.MCPSourceStatus{
		Sources:  fullServerMCPSources(),
		Revision: 7,
		Stale:    true,
	}}
	first := r.statusSnapshot()
	second := r.statusSnapshot()
	if !reflect.DeepEqual(first, second) || first.Revision != 7 || !first.Stale {
		t.Fatalf("snapshots differ: %+v vs %+v", first, second)
	}
	first.Sources[0].Name = "mutated"
	first.Sources[0].Servers[0].URL = "mutated"
	first.Sources[0].Diagnostics[0] = "mutated"
	if !reflect.DeepEqual(second.Sources, fullServerMCPSources()) {
		t.Fatalf("a mutated snapshot leaked into another snapshot: %+v", second.Sources)
	}
	third := r.statusSnapshot()
	if !reflect.DeepEqual(third.Sources, fullServerMCPSources()) {
		t.Fatalf("a mutated snapshot leaked into the cached status: %+v", third.Sources)
	}
}
