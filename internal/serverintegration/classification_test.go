package serverintegration

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/memory"
	"github.com/stacklok/mecatl/serverkit/server"
)

// TestInvariant_owned_access_is_classified is the part of the server tests'
// classification guard that covers root-module types. For memory.CallerStore,
// every exported method resolves to exactly one valid table entry, and every
// caller-owned one takes a context.Context first; every syscaller.Root resolves
// to exactly one valid shared-infrastructure entry
// (system_classification_test.go). The Service half stays in the server tests
// under the same name.
func TestInvariant_owned_access_is_classified(t *testing.T) {
	errs := ClassifyCallerStoreBoundaries()
	errs = append(errs, ClassifySystemBoundaries()...)
	if len(errs) > 0 {
		for _, err := range errs {
			t.Error(err)
		}
	}
}

// callerStoreAccessTable classifies memory.CallerStore's exported methods —
// the "cache/index" boundary (the local backing
// store operations for caller-partitioned user-model and project memory. Every
// method derives its namespace from the context-carried verified principal
// (session.PrincipalFromContext), so all are caller-owned by construction: a
// request with no verified principal is rejected (memory: verified caller is
// required), never silently namespaced to a shared/default bucket.
// callerStoreScopedRationale is shared by every CallerStore method.
// It is factored out so the repeated literal doesn't trip goconst.
//
// This is the only copy: server.ValidateClassifiedNames validates every entry,
// rationale included, while ClassifyCallerStoreBoundaries reflects against
// memory.CallerStore.
const callerStoreScopedRationale = "scoped() derives the namespace from the context principal on every call"

var callerStoreAccessTable = map[string]server.ClassificationEntry{
	"Remember": {Kind: server.KindCallerOwned, Rationale: callerStoreScopedRationale},
	"Inspect":  {Kind: server.KindCallerOwned, Rationale: callerStoreScopedRationale},
	"Recall":   {Kind: server.KindCallerOwned, Rationale: callerStoreScopedRationale},
	"List":     {Kind: server.KindCallerOwned, Rationale: callerStoreScopedRationale},
	"Index":    {Kind: server.KindCallerOwned, Rationale: callerStoreScopedRationale},
	"Search":   {Kind: server.KindCallerOwned, Rationale: callerStoreScopedRationale},
	"Forget":   {Kind: server.KindCallerOwned, Rationale: callerStoreScopedRationale},
	"Undo":     {Kind: server.KindCallerOwned, Rationale: callerStoreScopedRationale},
}

// ClassifyCallerStoreBoundaries walks every exported memory.CallerStore
// method (the cache/index boundary for caller-partitioned memory).
func ClassifyCallerStoreBoundaries() []error {
	t := reflect.TypeOf(&memory.CallerStore{})
	names := exportedMethodNames(t)
	errs := server.ValidateClassifiedNames("memory.CallerStore", callerStoreAccessTable, names)
	errs = append(errs, requireCallerOwnedContext("memory.CallerStore", t, callerStoreAccessTable)...)
	return errs
}

var contextType = reflect.TypeOf((*context.Context)(nil)).Elem()

// exportedMethodNames returns every exported method name on t, leaving out the
// test-only "ForTest" seams. A copy of the server's helper of the same name.
func exportedMethodNames(t reflect.Type) []string {
	names := make([]string, 0, t.NumMethod())
	for i := 0; i < t.NumMethod(); i++ {
		name := t.Method(i).Name
		if strings.HasSuffix(name, "ForTest") {
			continue
		}
		names = append(names, name)
	}
	return names
}

// requireCallerOwnedContext fails every table entry classified KindCallerOwned
// whose method on t has no leading context.Context parameter. A copy of the
// server's helper of the same name.
func requireCallerOwnedContext(surface string, t reflect.Type, table map[string]server.ClassificationEntry) []error {
	var errs []error
	for name, entry := range table {
		if entry.Kind != server.KindCallerOwned {
			continue
		}
		m, ok := t.MethodByName(name)
		if !ok {
			continue
		}
		if m.Type.NumIn() < 2 || m.Type.In(1) != contextType {
			errs = append(errs, fmt.Errorf("%s: %q is classified caller-owned but its first parameter is not context.Context — it cannot consult a caller's principal", surface, name))
		}
	}
	return errs
}
