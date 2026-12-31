package resourcegroup

import (
	"context"
	"fmt"
	"reflect"
)

// Resource is one resident instance owned by a Group.
type Resource interface {
	// Shutdown stops the resource during Group teardown. ctx stays live during a
	// graceful drain and is already canceled for involuntary teardown or a late
	// constructor result arriving after shutdown began. The Group waits for
	// Shutdown only within its teardown bound and never calls it twice.
	Shutdown(ctx context.Context) error
}

// --- Package-internal caller surface ---

// safeShutdown calls r.Shutdown, converting a panic into an error so one
// misbehaving resource cannot block or crash sibling teardown.
func safeShutdown(ctx context.Context, r Resource) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("resource shutdown panic: %v", rec)
		}
	}()
	return r.Shutdown(ctx)
}

// isNilResource reports a nil interface or a typed nil reference, which cannot
// be shut down and therefore never becomes resident.
func isNilResource(r Resource) bool {
	if r == nil {
		return true
	}
	switch v := reflect.ValueOf(r); v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return v.IsNil()
	}
	return false
}
