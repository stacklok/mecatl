package chatgpt

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestClassifyError(t *testing.T) {
	t.Parallel()

	sentinels := map[string]struct {
		err      error
		wantKind ErrorKind
		wantAuth bool
	}{
		"ErrTransientRefresh":       {ErrTransientRefresh, ErrorTransientRefresh, false},
		"ErrKeyUnavailable":         {ErrKeyUnavailable, ErrorKeyUnavailable, true},
		"ErrSecretServiceDetection": {ErrSecretServiceDetection, ErrorKeyUnavailable, true},
		"ErrIdentityMismatch":       {ErrIdentityMismatch, ErrorIdentityMismatch, true},
		"ErrPlanUsageNotEnabled":    {ErrPlanUsageNotEnabled, ErrorPlanUsageDisabled, true},
		"ErrSignedOut":              {ErrSignedOut, ErrorSignedOut, true},
		"ErrNotEnrolled":            {ErrNotEnrolled, ErrorSignedOut, true},
		"ErrInvalidClient":          {ErrInvalidClient, ErrorInvalidClient, true},
		"ErrStateInvalid":           {ErrStateInvalid, ErrorStateInvalid, true},
		"ErrBackendConflict":        {ErrBackendConflict, ErrorStateInvalid, true},
		"ErrRefusedRequest":         {ErrRefusedRequest, ErrorPolicyRefused, true},
		"ErrRedirectRefused":        {ErrRedirectRefused, ErrorPolicyRefused, true},
	}

	// Exhaustiveness guard: every exported Err* sentinel in errors.go must be
	// classified so new sentinels cannot fall through *url.Error as net.Error.
	parsed, err := parser.ParseFile(token.NewFileSet(), "errors.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse errors.go: %v", err)
	}
	found := 0
	for _, decl := range parsed.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for _, ident := range vs.Names {
				if !strings.HasPrefix(ident.Name, "Err") {
					continue
				}
				found++
				if _, listed := sentinels[ident.Name]; !listed {
					t.Errorf("exported sentinel %s in errors.go is missing from ClassifyError table", ident.Name)
				}
			}
		}
	}
	if found != len(sentinels) {
		t.Fatalf("found %d exported Err* sentinels in errors.go, table has %d", found, len(sentinels))
	}

	wrapURL := func(err error) error {
		return &url.Error{Op: "Post", URL: APIBaseURL + "/responses", Err: err}
	}
	for name, tc := range sentinels {
		for _, candidate := range []error{tc.err, wrapURL(tc.err)} {
			got := ClassifyError(candidate)
			if got != tc.wantKind || got.IsAuth() != tc.wantAuth {
				t.Errorf("%s (%T): ClassifyError = %v (IsAuth=%v), want %v (IsAuth=%v)",
					name, candidate, got, got.IsAuth(), tc.wantKind, tc.wantAuth)
			}
		}
	}

	// Precedence: transient refresh wins over wrapped auth status; identity
	// mismatch wins over the signed-out sentinel it wraps alongside.
	transientAuth := wrapURL(fmt.Errorf("%w: %w", ErrTransientRefresh, &StatusError{Code: http.StatusUnauthorized}))
	if got := ClassifyError(transientAuth); got != ErrorTransientRefresh || got.IsAuth() {
		t.Errorf("transient wrapping 401 = %v (IsAuth=%v), want ErrorTransientRefresh", got, got.IsAuth())
	}
	identitySignedOut := wrapURL(fmt.Errorf("chatgpt: %w: %w", ErrSignedOut, ErrIdentityMismatch))
	if got := ClassifyError(identitySignedOut); got != ErrorIdentityMismatch || !got.IsAuth() {
		t.Errorf("signed-out + identity-mismatch = %v (IsAuth=%v), want ErrorIdentityMismatch", got, got.IsAuth())
	}

	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		if got := ClassifyError(wrapURL(&StatusError{Code: code})); got != ErrorUnauthorized || !got.IsAuth() {
			t.Errorf("StatusError{%d} = %v (IsAuth=%v), want ErrorUnauthorized", code, got, got.IsAuth())
		}
	}
	for _, err := range []error{
		nil,
		&StatusError{Code: http.StatusInternalServerError},
		&StatusError{Code: http.StatusTooManyRequests},
		wrapURL(errors.New("dial tcp: connection refused")),
	} {
		if got := ClassifyError(err); got != ErrorOther || got.IsAuth() {
			t.Errorf("ClassifyError(%v) = %v (IsAuth=%v), want ErrorOther", err, got, got.IsAuth())
		}
	}
}
