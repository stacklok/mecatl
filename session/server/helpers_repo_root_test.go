package server

import (
	"os"
	"path/filepath"
	"testing"
)

// repoRoot returns the directory of the checkout: the nearest directory above the
// test's working directory (or that directory itself) that holds go.work. It fails
// the test when there is none; it never skips, because a skipped guard on the wire
// contract would pass vacuously.
//
// This file has an identical twin, helpers_repo_root_external_test.go, for the
// package server_test files of this directory. Keep the two bodies in step.
func repoRoot(t *testing.T) string {
	t.Helper()
	start, err := os.Getwd()
	if err != nil {
		t.Fatalf("repoRoot: getwd: %v", err)
	}
	for dir := start; ; {
		if info, statErr := os.Stat(filepath.Join(dir, "go.work")); statErr == nil && !info.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("repoRoot: no go.work found in %s or any parent directory (looked for %s): the checkout-reading tests need the repository checkout above the test", start, filepath.Join(start, "go.work"))
		}
		dir = parent
	}
}
